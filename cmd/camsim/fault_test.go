package main

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/takiren/network-camsim/internal/api"
	"github.com/takiren/network-camsim/internal/fault"
)

func TestCLIFault(t *testing.T) {
	apiURL := startDaemon(t, `cameras:
  - name: entrance
  - name: gate
    count: 2
  - name: sched
    faults:
      steps:
        - after: 0s
          freeze: {}
        - after: 1h
          offline: {mode: blackhole}
          for: 90s
`)
	status := func() map[string]api.Camera {
		t.Helper()
		var st api.Status
		if err := json.Unmarshal([]byte(mustRun(t, "status", "-o", "json", "--api", apiURL)), &st); err != nil {
			t.Fatal(err)
		}
		m := map[string]api.Camera{}
		for _, c := range st.Cameras {
			m[c.Name] = c
		}
		return m
	}

	// A camera matched twice is faulted (and printed) once.
	out := mustRun(t, "fault", "gate-*", "gate-01", "--api", apiURL,
		"--loss", "0.05", "--delay", "200ms", "--jitter", "50ms", "--rtsp-error", "describe=503",
		"--clock-skew", "-10m", "--offline", "--idr-only", "--auth-fail", "--for", "1h")
	if got, want := firstColumn(out), []string{"gate-01", "gate-02"}; !slices.Equal(got, want) {
		t.Fatalf("fault printed %v, want %v", got, want)
	}
	st := status()
	if len(st["entrance"].Faults) != 0 {
		t.Errorf("entrance = %+v", st["entrance"].Faults)
	}
	for _, n := range []string{"gate-01", "gate-02"} {
		var all fault.Set
		for _, a := range st[n].Faults {
			if a.Remaining <= 0 || a.Remaining.D() > time.Hour {
				t.Errorf("%s: %s remaining %v", n, a.Kind, a.Remaining.D())
			}
			switch a.Kind {
			case fault.KindLoss:
				all.Loss = a.Fault.Loss
			case fault.KindDelay:
				all.Delay = a.Fault.Delay
			case fault.KindRTSPError:
				all.RTSPError = a.Fault.RTSPError
			case fault.KindClockSkew:
				all.ClockSkew = a.Fault.ClockSkew
			case fault.KindOffline:
				all.Offline = a.Fault.Offline
			}
		}
		if len(st[n].Faults) != 7 || all.Loss.Rate != 0.05 || all.Delay.Base.D() != 200*time.Millisecond ||
			all.Delay.Jitter.D() != 50*time.Millisecond || *all.RTSPError != (fault.RTSPError{Method: "DESCRIBE", Status: 503}) ||
			all.ClockSkew.Offset.D() != -10*time.Minute || all.Offline.EffectiveMode() != fault.OfflineRefuse {
			t.Errorf("%s faults = %+v", n, st[n].Faults)
		}
	}

	table := mustRun(t, "status", "--api", apiURL)
	for _, re := range []string{
		`cameras: 4 \(running 1, faulted 3\)`,
		`gate-01 .* faulted +0 +offline refuse \(\S+ left\), loss 5% \(\S+ left\), delay 200ms±50ms`,
		`sched .* faulted +0 +freeze\n`,
		`entrance .* running +0 +-\n`,
	} {
		if !regexp.MustCompile(re).MatchString(table) {
			t.Errorf("status lacks %q:\n%s", re, table)
		}
	}
	detail := mustRun(t, "status", "sched", "--api", apiURL)
	for _, want := range []string{"after 0s: freeze\n", "after 1h: offline blackhole for 1m30s\n"} {
		if !strings.Contains(detail, want) {
			t.Errorf("status sched lacks %q:\n%s", want, detail)
		}
	}

	// --clear leaves the scenario running and says so.
	r := camsim(t, "", "fault", "*", "--clear", "--api", apiURL)
	if r.code != exitOK || len(firstColumn(r.stdout)) != 4 || !strings.Contains(r.stderr, "sched: still in effect") {
		t.Errorf("clear: %+v", r)
	}
	if st := status(); len(st["gate-01"].Faults) != 0 || len(st["sched"].Faults) != 1 {
		t.Errorf("after clear: %+v", st)
	}

	// Arguments matching nothing fail, the others are processed.
	r = camsim(t, "", "fault", "nope", "x-*", "entrance", "--offline=blackhole", "--api", apiURL)
	if r.code != exitError || r.stdout != "entrance\n" || !strings.Contains(r.stderr, `"nope"`) || !strings.Contains(r.stderr, `"x-*"`) {
		t.Errorf("partial match: %+v", r)
	}
	if f := status()["entrance"].Faults; len(f) != 1 || f[0].Fault.Offline.Mode != fault.OfflineBlackhole {
		t.Errorf("entrance = %+v", f)
	}
}

func TestCLIFaultUsage(t *testing.T) {
	for _, args := range [][]string{
		{"fault"},
		{"fault", "--freeze"},
		{"fault", "a"},
		{"fault", "a", "--for", "10s"},
		{"fault", "[", "--freeze"},
		{"fault", "a", "--freeze", "--for", "0s"},
		{"fault", "a", "--freeze", "--for=-1s"},
		{"fault", "a", "--freeze", "--clear"},
		{"fault", "a", "--clear", "--for", "1s"},
		{"fault", "a", "--offline=bogus"},
		{"fault", "a", "--loss", "1.5"},
		{"fault", "a", "--loss", "x"},
		{"fault", "a", "--delay=-1s"},
		{"fault", "a", "--rtsp-error", "DESCRIBE"},
		{"fault", "a", "--rtsp-error", "SETUP=200"},
		{"fault", "a", "--rtsp-error", "BOGUS=503"},
		{"fault", "a", "--jitter", "2000000h"},
		{"fault", "a", "--bogus"},
	} {
		// Usage errors are found before connecting (nothing listens there).
		if r := camsim(t, "", append(args, "--api", "127.0.0.1:1")...); r.code != exitUsage {
			t.Errorf("%v: exit %d, want %d (%s)", args, r.code, exitUsage, r.stderr)
		}
	}
	if r := camsim(t, "", "fault", "a", "--freeze", "--api", "127.0.0.1:1"); r.code != exitUnreachable {
		t.Errorf("unreachable API: exit %d (%s)", r.code, r.stderr)
	}
}

func TestShortDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "0s", 200 * time.Millisecond: "200ms", time.Microsecond: "1ms",
		24100 * time.Millisecond: "25s", time.Minute: "1m", 10 * time.Second: "10s",
		time.Hour: "1h", 90 * time.Minute: "1h30m", time.Hour + time.Second: "1h0m1s",
		-10 * time.Minute: "-10m",
	} {
		if got := shortDuration(d); got != want {
			t.Errorf("shortDuration(%d) = %q, want %q", d, got, want)
		}
	}
}

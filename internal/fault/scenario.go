package fault

import (
	"errors"
	"fmt"
	"time"
)

// Step is one entry of a Scenario: the faults in Set become active After the
// scenario starts and stay active For long. A zero For means "until the end"
// (only allowed without Loop, except for disconnect-only steps).
//
// A disconnect fires once at After; For does not make it last. For still
// counts toward the loop cycle length (see Scenario.Loop), which is how a
// periodic disconnect is written.
type Step struct {
	After Duration `yaml:"after" json:"after"`
	Set   `yaml:",inline"`
	For   Duration `yaml:"for,omitempty" json:"for,omitempty"`
}

func (st *Step) start() time.Duration { return st.After.D() }
func (st *Step) end() time.Duration   { return st.After.D() + st.For.D() }

// lasting reports whether the step has faults other than disconnect.
func (st *Step) lasting() bool {
	o := st.Set
	o.Disconnect = nil
	return !o.IsEmpty()
}

// activeAt reports whether the step's lasting faults are active at offset o
// (relative to the start of the scenario or of the current loop cycle).
func (st *Step) activeAt(o time.Duration) bool {
	if o < st.start() {
		return false
	}
	return st.For == 0 || o < st.end()
}

// Scenario is a time-driven fault schedule (design 8.3). It is the value of
// a camera's "faults:" key in the configuration file. The zero value is an
// empty scenario.
type Scenario struct {
	// Loop restarts the scenario after its last step ends. The cycle length
	// is the latest end (After+For) of all steps, including disconnect-only
	// steps. For example, a disconnect every 10 seconds is:
	//
	//	loop: true
	//	steps:
	//	  - after: 0s
	//	    disconnect: {}
	//	    for: 10s
	Loop  bool   `yaml:"loop,omitempty" json:"loop,omitempty"`
	Steps []Step `yaml:"steps,omitempty" json:"steps,omitempty"`
}

// IsEmpty reports whether the scenario has no steps.
func (sc *Scenario) IsEmpty() bool { return len(sc.Steps) == 0 }

// cycle returns the loop cycle length (the latest step end).
func (sc *Scenario) cycle() time.Duration {
	var c time.Duration
	for i := range sc.Steps {
		c = max(c, sc.Steps[i].end())
	}
	return c
}

// Validate checks the scenario.
func (sc *Scenario) Validate() error {
	var errs []error
	for i := range sc.Steps {
		st := &sc.Steps[i]
		wrap := func(err error) error { return fmt.Errorf("steps[%d]: %w", i, err) }
		if st.After < 0 || st.For < 0 {
			errs = append(errs, wrap(errors.New("after and for must not be negative")))
		}
		if err := errors.Join(checkDuration("after", st.After), checkDuration("for", st.For)); err != nil {
			errs = append(errs, wrap(err))
		}
		if st.IsEmpty() {
			errs = append(errs, wrap(errors.New("no fault specified")))
		}
		if err := st.Validate(); err != nil {
			errs = append(errs, wrap(err))
		}
	}
	if sc.Loop && len(sc.Steps) > 0 && len(errs) == 0 {
		c := sc.cycle()
		if c <= 0 {
			errs = append(errs, errors.New("loop: cycle length is zero"))
		}
		for i := range sc.Steps {
			st := &sc.Steps[i]
			if st.For == 0 && st.lasting() {
				errs = append(errs, fmt.Errorf("steps[%d]: for is required when loop is true", i))
			}
			if st.For == 0 && st.start() >= c && c > 0 {
				errs = append(errs, fmt.Errorf("steps[%d]: after must be before the cycle end (%v) when loop is true", i, c))
			}
		}
	}
	return errors.Join(errs...)
}

// Injection is a runtime fault injection (CLI "camsim fault" and the
// control API). It has the same shape as a scenario step without "after".
type Injection struct {
	Set `yaml:",inline"`
	// For is how long the faults last. Zero means until cleared.
	For Duration `yaml:"for,omitempty" json:"for,omitempty"`
}

// Validate checks the injection.
func (in *Injection) Validate() error {
	var errs []error
	if in.For < 0 {
		errs = append(errs, errors.New("for must not be negative"))
	}
	if err := checkDuration("for", in.For); err != nil {
		errs = append(errs, err)
	}
	if in.IsEmpty() {
		errs = append(errs, errors.New("no fault specified"))
	}
	if err := in.Set.Validate(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

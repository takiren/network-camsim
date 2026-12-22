#!/bin/sh
# End-to-end test of ip mode (docs/design.md, section 16).
#
# Usage: deploy/e2e.sh
#
# Needs Docker with compose v2 on a Linux kernel (Linux, OrbStack, ...).
#
#  1. Starts deploy/compose.yaml and checks several cameras with ffprobe from
#     another container on the "camsim" network (TCP and UDP, Digest auth),
#     and that the clock video of back-door changes on every frame.
#     Checks ONVIF and the snapshot with curl: GetDeviceInformation,
#     GetCapabilities, GetStreamUri (whose URL is then probed) and
#     /snapshot.jpg, with HTTP Digest auth. With the CLI in the container,
#     adds a camera, takes it offline and back (camsim fault) and removes
#     it; reads it through the API at 172.30.0.10:9000 from another
#     container.
#  2. Checks the IP alias lifecycle on a real kernel: camsim removes a stale
#     alias left in the pool at startup, adds one alias per camera and
#     removes them all on shutdown.
#
# Containers and the network are torn down on exit (also on Ctrl-C / SIGTERM).
# Set KEEP=1 to leave them running. The images network-camsim:dev (the same
# tag compose builds) and camsim-e2e-ffmpeg are kept as a build cache; remove
# them with `docker rmi network-camsim:dev camsim-e2e-ffmpeg`.
#
# CAUTION: this uses the fixed names of deploy/compose.yaml (project and
# network "camsim", 172.30.0.0/16) and runs `docker compose down` at the end.
# It refuses to start if a "camsim" network or camsim-e2e-* container
# already exists, so stop your own camsim environment first.
set -eu

cd "$(dirname "$0")"
compose="docker compose -f compose.yaml"
ffmpeg_image=camsim-e2e-ffmpeg
netns=camsim-e2e-netns
cam=camsim-e2e-cam

log() { printf '\n=== %s\n' "$*"; }
fail() {
	echo "FAIL: $*" >&2
	exit 1
}

cleanup() {
	status=$?
	if [ "$status" -ne 0 ]; then
		log "logs (exit status $status)"
		$compose logs --no-color camsim || true
		if docker inspect "$cam" >/dev/null 2>&1; then docker logs "$cam" 2>&1 || true; fi
	fi
	if [ "${KEEP:-0}" = 1 ]; then
		return
	fi
	docker rm -f "$cam" "$netns" >/dev/null 2>&1 || true
	$compose down --volumes --remove-orphans >/dev/null 2>&1 || true
}

# Refuse to touch an environment this script did not create.
if docker network inspect camsim >/dev/null 2>&1; then
	fail "a docker network named \"camsim\" already exists (is camsim running?); stop it first: docker compose -f deploy/compose.yaml down"
fi
if [ -n "$(docker ps -aq --filter "name=^($netns|$cam)\$")" ]; then
	fail "$netns or $cam already exists; remove it first: docker rm -f $netns $cam"
fi

trap cleanup EXIT
# dash does not run the EXIT trap when killed by a signal: exit explicitly.
trap 'exit 130' INT
trap 'exit 143' TERM

# probe URL TRANSPORT: prints "codec,width,height" of the video stream.
probe() {
	docker run --rm --network camsim "$ffmpeg_image" \
		ffprobe -v error -rtsp_transport "$2" -timeout 5000000 \
		-select_streams v:0 -show_entries stream=codec_name,width,height -of csv=p=0 "$1"
}

# expect_stream URL TRANSPORT: retries for up to 30 s (startup).
expect_stream() {
	i=0
	while :; do
		if out=$(probe "$1" "$2" 2>&1) && [ "$out" = "h264,1920,1080" ]; then
			echo "ok   $2 $1"
			return 0
		fi
		i=$((i + 1))
		[ "$i" -lt 30 ] || fail "$2 $1: $out"
		sleep 1
	done
}

# curl_ ARGS...: runs curl in a container on the camsim network.
curl_() {
	docker run --rm --network camsim "$ffmpeg_image" curl -sS --max-time 10 "$@"
}

# soap URL BODY [USER:PASSWORD]: posts a SOAP 1.2 request (HTTP Digest auth
# when credentials are given) and prints the response.
soap() {
	env='<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body>'"$2"'</s:Body></s:Envelope>'
	if [ $# -ge 3 ]; then
		curl_ --digest -u "$3" -H 'Content-Type: application/soap+xml' -d "$env" "$1"
	else
		curl_ -H 'Content-Type: application/soap+xml' -d "$env" "$1"
	fi
}

# element NAME: prints the text of the first <NAME> element of stdin.
element() {
	sed -n "s|.*<$1>\([^<]*\)</$1>.*|\1|p" | head -n 1
}

# aliases CONTAINER: lists the IPv4 addresses on eth0 inside the pool.
aliases() {
	docker run --rm --network "container:$1" "$ffmpeg_image" ip -4 -o addr show dev eth0 |
		awk '{print $4}' | grep '^172\.30\.1\.' | sort -t . -k 4 -n || true
}

log "build"
$compose build
docker build -q --target ffmpeg -t "$ffmpeg_image" -f Dockerfile .. >/dev/null

log "1. compose up and ffprobe several cameras"
$compose up -d
expect_stream rtsp://admin:admin@172.30.1.1/stream1 tcp      # entrance
expect_stream rtsp://admin:admin@172.30.1.1/stream1 udp
expect_stream rtsp://admin:gatepass@172.30.1.2/stream1 tcp   # gate-01
expect_stream rtsp://admin:gatepass@172.30.1.3/stream1 udp   # gate-02
expect_stream rtsp://admin:gatepass@172.30.1.4/stream1 tcp   # gate-03
expect_stream rtsp://172.30.1.50/stream1 tcp                 # back-door (fixed IP, no auth)
expect_stream rtsp://172.30.1.50/stream1 udp
# back-door plays the clock: only its digits move, so 20 distinct pictures in
# 20 frames show that the time is burned in and running.
got=$(docker run --rm --network camsim "$ffmpeg_image" \
	ffmpeg -nostdin -v error -rtsp_transport tcp -i rtsp://172.30.1.50/stream1 \
	-frames:v 20 -fps_mode passthrough -f framemd5 - |
	awk -F, '!/^#/ && !seen[$NF]++ { n++ } END { print n + 0 }')
[ "$got" = 20 ] || fail "clock video: $got distinct pictures in 20 frames"
echo "ok   clock video (back-door): 20 distinct pictures in 20 frames"
if out=$(probe rtsp://admin:wrong@172.30.1.2/stream1 tcp 2>&1); then
	fail "wrong password accepted"
fi
echo "$out" | grep -q 401 || fail "wrong password: $out"
echo "ok   wrong password rejected with 401"
if probe rtsp://172.30.1.5/stream1 tcp >/dev/null 2>&1; then
	fail "unassigned address 172.30.1.5 answered"
fi
echo "ok   unassigned address does not answer"

log "1b. ONVIF and snapshot"
tds='xmlns="http://www.onvif.org/ver10/device/wsdl"'
trt='xmlns="http://www.onvif.org/ver10/media/wsdl"'
got=$(soap http://172.30.1.1/onvif/device_service "<GetDeviceInformation $tds/>" admin:admin | element tds:Manufacturer)
[ "$got" = CamSim ] || fail "GetDeviceInformation: manufacturer \"$got\""
echo "ok   GetDeviceInformation (Digest): manufacturer $got"
got=$(curl_ --digest -u admin:wrong -o /dev/null -w '%{http_code}' -H 'Content-Type: application/soap+xml' \
	-d '<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body><GetDeviceInformation '"$tds"'/></s:Body></s:Envelope>' \
	http://172.30.1.1/onvif/device_service) || true
[ "$got" = 401 ] || fail "GetDeviceInformation with a wrong password: HTTP $got, want 401"
echo "ok   GetDeviceInformation rejects a wrong password with 401"
got=$(soap http://172.30.1.1/onvif/device_service "<GetCapabilities $tds/>" | grep -o 'http://[^<]*media_service')
[ "$got" = http://172.30.1.1/onvif/media_service ] || fail "GetCapabilities: media XAddr \"$got\""
echo "ok   GetCapabilities: media XAddr $got"
uri=$(soap http://172.30.1.2/onvif/media_service "<GetStreamUri $trt><ProfileToken>main</ProfileToken></GetStreamUri>" admin:gatepass | element tt:Uri)
[ "$uri" = rtsp://172.30.1.2/stream1 ] || fail "GetStreamUri (gate-01): \"$uri\""
echo "ok   GetStreamUri (gate-01, Digest): $uri"
expect_stream "$(echo "$uri" | sed 's|rtsp://|rtsp://admin:gatepass@|')" tcp
uri=$(soap http://172.30.1.50/onvif/media_service "<GetStreamUri $trt><ProfileToken>main</ProfileToken></GetStreamUri>" | element tt:Uri)
[ "$uri" = rtsp://172.30.1.50/stream1 ] || fail "GetStreamUri (back-door): \"$uri\""
echo "ok   GetStreamUri (back-door, no auth): $uri"
got=$(curl_ -o /dev/null -w '%{http_code}' http://172.30.1.1/snapshot.jpg)
[ "$got" = 401 ] || fail "snapshot without credentials: $got"
got=$(curl_ --digest -u admin:admin -o /dev/null -w '%{http_code} %{content_type}' http://172.30.1.1/snapshot.jpg)
[ "$got" = "200 image/jpeg" ] || fail "snapshot: $got"
echo "ok   /snapshot.jpg: 401 without credentials, $got with Digest"

log "1c. Control API and CLI"
out=$($compose exec -T camsim camsim status)
echo "$out" | grep -Eq '^entrance +172\.30\.1\.1 +rtsp://172\.30\.1\.1/stream1 +http://172\.30\.1\.1/onvif/device_service +80 +running' ||
	fail "camsim status: $out"
echo "ok   camsim status (in the container)"
out=$($compose exec -T camsim camsim add lobby --no-auth)
[ "$out" = "lobby  rtsp://172.30.1.5/stream1  http://172.30.1.5/onvif/device_service" ] || fail "camsim add: $out"
echo "ok   camsim add: $out"
expect_stream rtsp://172.30.1.5/stream1 tcp
# The API from another container on the camsim network.
out=$(curl_ http://172.30.0.10:9000/api/v1/cameras/lobby)
echo "$out" | grep -q '"ip": "172.30.1.5"' || fail "GET /api/v1/cameras/lobby: $out"
echo "ok   API at 172.30.0.10:9000: lobby has ip 172.30.1.5"
out=$($compose exec -T camsim camsim fault 'lob*' --offline)
[ "$out" = lobby ] || fail "camsim fault: $out"
if probe rtsp://172.30.1.5/stream1 tcp >/dev/null 2>&1; then
	fail "offline camera 172.30.1.5 still answers"
fi
out=$($compose exec -T camsim camsim status)
echo "$out" | grep -Eq '^lobby .* faulted .* offline refuse' || fail "status of an offline camera: $out"
$compose exec -T camsim camsim fault lobby --clear >/dev/null
expect_stream rtsp://172.30.1.5/stream1 tcp
echo "ok   camsim fault: lobby offline and back"
out=$($compose exec -T camsim camsim remove 'lob*')
[ "$out" = lobby ] || fail "camsim remove: $out"
if probe rtsp://172.30.1.5/stream1 tcp >/dev/null 2>&1; then
	fail "removed camera 172.30.1.5 still answers"
fi
echo "ok   camsim remove: lobby no longer answers"

log "2. alias lifecycle"
# The compose camsim uses the same pool; stop it so the addresses are free.
$compose stop camsim
# A container holding a network namespace that outlives camsim, with a
# stale alias as if a previous camsim had been killed.
docker run -d --name "$netns" --network camsim --ip 172.30.0.20 --cap-add NET_ADMIN \
	"$ffmpeg_image" sleep 600 >/dev/null
docker exec "$netns" ip addr add 172.30.1.200/16 dev eth0 label eth0:cs
# Same hardening as deploy/compose.yaml.
docker run -d --name "$cam" --network "container:$netns" \
	--cap-drop ALL --cap-add NET_ADMIN --cap-add NET_BIND_SERVICE \
	--security-opt no-new-privileges:true --read-only \
	network-camsim:dev >/dev/null
expect_stream rtsp://admin:admin@172.30.1.1/stream1 tcp
# The HTTP server of a camera starts right after its RTSP server: retry
# briefly instead of relying on the RTSP check above.
i=0
while :; do
	got=$(soap http://172.30.1.1/onvif/device_service "<GetDeviceInformation $tds/>" admin:admin 2>/dev/null | element tds:Manufacturer)
	[ "$got" = CamSim ] && break
	i=$((i + 1))
	[ "$i" -lt 10 ] || fail "ONVIF under the hardened container: \"$got\""
	sleep 1
done
echo "ok   ONVIF on :80 under cap_drop ALL + NET_BIND_SERVICE"
docker logs "$cam" 2>&1 | grep -q 'removed stale camera ip aliases.*172.30.1.200' ||
	fail "stale alias not reported as removed"
got=$(aliases "$netns" | tr '\n' ' ')
[ "$got" = "172.30.1.1/16 172.30.1.2/16 172.30.1.3/16 172.30.1.4/16 172.30.1.50/16 " ] ||
	fail "aliases while running: $got"
echo "ok   stale alias removed, one alias per camera: $got"
docker stop "$cam" >/dev/null
got=$(aliases "$netns")
[ -z "$got" ] || fail "aliases left after shutdown: $got"
echo "ok   all aliases removed on shutdown"

log "PASS"

// Package onvif implements the ONVIF Device and Media (ver10) services of a
// simulated camera (docs/design.md chapters 7 and 9).
//
// The camera layer implements [Device] and mounts the [http.Handler]
// returned by [NewHandler]. The fault injector plugs into [Hooks].
//
// # Protocol
//
// SOAP 1.2 (application/soap+xml) is the primary binding; SOAP 1.1 requests
// (text/xml) are accepted and answered with a SOAP 1.1 envelope. Requests are
// dispatched on the namespace and local name of the first element of the
// Body; unknown actions get env:Receiver / ter:ActionNotSupported. Responses
// are rendered from text/template templates in templates/, and every value
// inserted into them is XML escaped.
//
// HTTP status codes of faults follow the SOAP 1.2 HTTP binding referenced by
// the ONVIF Core Specification: 400 for env:Sender, 500 otherwise. SOAP 1.1
// faults always use 500.
//
// # Authentication
//
// WS-Security UsernameToken (PasswordDigest and PasswordText) and HTTP Digest
// (MD5, qop=auth) are accepted; either one is enough. PRE_AUTH actions
// (GetSystemDateAndTime, GetCapabilities, GetServices, GetServiceCapabilities
// of the device service, GetHostname) are served without authentication.
// UsernameToken Created must be within the time tolerance of the device clock
// and a nonce cannot be reused while it could still pass that check. The
// replay cache is bounded (8192 nonces); under a flood the nonces closest to
// expiry are evicted early and their replays are not detected.
//
// Failures are answered with env:Sender / ter:NotAuthorized:
//   - no credentials, or a bad HTTP Digest: HTTP 401 with a
//     WWW-Authenticate Digest challenge (so HTTP Digest clients can retry);
//   - a rejected UsernameToken: HTTP 400, the status of env:Sender faults.
//
// Non-SOAP resources of the camera (the JPEG snapshot) can be guarded with
// the same credentials through [Handler.Protect] (HTTP Digest only).
package onvif

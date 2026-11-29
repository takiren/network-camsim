package onvif

import (
	"fmt"
	"net/http"
	"strings"
)

// FaultCode is the top level SOAP 1.2 fault code (env:Code/env:Value).
type FaultCode string

// SOAP 1.2 fault codes.
const (
	CodeVersionMismatch FaultCode = "VersionMismatch"
	CodeMustUnderstand  FaultCode = "MustUnderstand"
	CodeSender          FaultCode = "Sender"
	CodeReceiver        FaultCode = "Receiver"
)

// Fault is a SOAP fault returned to the client. Subcodes are local names in
// the ONVIF error namespace (ter, http://www.onvif.org/ver10/error), outermost
// first, e.g. {"InvalidArgVal", "NoProfile"}. An empty Code is sent as
// env:Receiver.
type Fault struct {
	Code     FaultCode
	Subcodes []string
	Reason   string
}

// Error implements error.
func (f *Fault) Error() string {
	parts := append([]string{"env:" + string(f.Code)}, f.Subcodes...)
	return fmt.Sprintf("soap fault %s: %s", strings.Join(parts, "/"), f.Reason)
}

// HTTPStatus returns the status code used for the fault in the SOAP 1.2
// HTTP binding: 400 for env:Sender and 500 for everything else. SOAP 1.1
// requests always get 500 as required by the SOAP 1.1 HTTP binding.
func (f *Fault) HTTPStatus() int {
	if f.Code == CodeSender {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// ONVIF generic faults (ONVIF Core Specification, "Generic faults").

// ErrActionNotSupported is returned for actions the simulator does not
// implement (env:Receiver / ter:ActionNotSupported).
func ErrActionNotSupported() *Fault {
	return &Fault{Code: CodeReceiver, Subcodes: []string{"ActionNotSupported"}, Reason: "Optional Action Not Implemented"}
}

// ErrNotAuthorized is returned when authentication fails
// (env:Sender / ter:NotAuthorized).
func ErrNotAuthorized() *Fault {
	return &Fault{Code: CodeSender, Subcodes: []string{"NotAuthorized"}, Reason: "Sender not Authorized"}
}

// ErrActionFailed is a generic receiver failure (env:Receiver / ter:Action).
// It is the natural choice for injected onvif_error faults.
func ErrActionFailed(reason string) *Fault {
	if reason == "" {
		reason = "Action failed"
	}
	return &Fault{Code: CodeReceiver, Subcodes: []string{"Action"}, Reason: reason}
}

func errWellFormed(reason string) *Fault {
	return &Fault{Code: CodeSender, Subcodes: []string{"WellFormed"}, Reason: reason}
}

func errVersionMismatch() *Fault {
	return &Fault{Code: CodeVersionMismatch, Reason: "SOAP version mismatch"}
}

func errInvalidArgVal(sub, reason string) *Fault {
	return &Fault{Code: CodeSender, Subcodes: []string{"InvalidArgVal", sub}, Reason: reason}
}

func errInternal(reason string) *Fault {
	return &Fault{Code: CodeReceiver, Subcodes: []string{"Action"}, Reason: reason}
}

package fault

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// A fault written as null ("freeze:" or "freeze: null" in YAML,
// {"freeze": null} in JSON) would otherwise decode to a nil pointer and be
// silently ignored. Step and Injection therefore look for null fault keys
// after decoding:
//
//   - Kinds whose zero parameters already mean something useful accept null
//     as {}: offline (refuse), disconnect, freeze, idr_only, auth_fail and
//     ts_jump (zero offset means the integration's default jump).
//   - Kinds that need parameters reject null, so that a no-op fault such as
//     "loss: null" (rate 0) or "clock_skew: null" (offset 0) is never created
//     by accident: loss, delay, rtsp_error, onvif_error, onvif_delay and
//     clock_skew. onvif_error is rejected as well to keep the rule simple:
//     every kind with parameters needs an explicit {} or parameters.
//
// JSON decoding of Step and Injection is always strict: unknown keys, also
// inside fault parameters, are errors even if the caller's json.Decoder does
// not use DisallowUnknownFields (an UnmarshalJSON method cannot see the
// caller's options). This keeps a typo in a control API request from being
// silently dropped. YAML strictness follows the caller's decoder options
// (goccy passes them through to UnmarshalYAML).
//
// Known limitation: the error for a rejected null carries the key name but
// neither the YAML line/column nor the step index.
//
// TODO: implement yaml.NodeUnmarshaler (UnmarshalYAML(ast.Node)) instead of
// InterfaceUnmarshaler, decode with yaml.NodeToValue and report the null
// node's token position. Caller options are not passed to NodeUnmarshaler,
// so that would also make YAML decoding of Step and Injection always strict.
//
// Set itself has no unmarshal methods on purpose: they would be promoted to
// Step and Injection, which embed it, and break decoding of their own
// fields.

// applyNulls replaces null fault keys with empty faults or reports an error.
// Keys that are not fault kinds are ignored.
func applyNulls(s *Set, nullKeys []string) error {
	var errs []error
	for _, key := range nullKeys {
		switch Kind(key) {
		case KindOffline:
			s.Offline = &Offline{}
		case KindDisconnect:
			s.Disconnect = &Disconnect{}
		case KindFreeze:
			s.Freeze = &Freeze{}
		case KindIDROnly:
			s.IDROnly = &IDROnly{}
		case KindAuthFail:
			s.AuthFail = &AuthFail{}
		case KindTSJump:
			s.TSJump = &TSJump{}
		case KindLoss, KindDelay, KindRTSPError, KindONVIFError, KindONVIFDelay, KindClockSkew:
			errs = append(errs, fmt.Errorf("%s: must not be null; specify its parameters", key))
		}
	}
	return errors.Join(errs...)
}

// decodeStrictJSON decodes b into v, rejecting unknown fields.
func decodeStrictJSON(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// jsonNullKeys returns the fault kinds written as null in the JSON object b.
// Keys are matched against the known kinds case-insensitively, as
// encoding/json matches field names. Unknown keys have already been
// rejected by decodeStrictJSON.
func jsonNullKeys(b []byte) ([]string, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	var keys []string
	for k, v := range m {
		if !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			continue
		}
		for _, kind := range Kinds {
			if strings.EqualFold(k, string(kind)) {
				keys = append(keys, string(kind))
				break
			}
		}
	}
	return keys, nil
}

func yamlNullKeys(unmarshal func(any) error) ([]string, error) {
	var m map[string]any
	if err := unmarshal(&m); err != nil {
		return nil, err
	}
	var keys []string
	for k, v := range m {
		if v == nil {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

// UnmarshalJSON implements json.Unmarshaler (see the null handling above).
func (st *Step) UnmarshalJSON(b []byte) error {
	type plain Step
	var p plain
	if err := decodeStrictJSON(b, &p); err != nil {
		return err
	}
	keys, err := jsonNullKeys(b)
	if err != nil {
		return err
	}
	if err := applyNulls(&p.Set, keys); err != nil {
		return err
	}
	*st = Step(p)
	return nil
}

// UnmarshalYAML implements yaml.InterfaceUnmarshaler (see the null handling
// above).
func (st *Step) UnmarshalYAML(unmarshal func(any) error) error {
	type plain Step
	var p plain
	if err := unmarshal(&p); err != nil {
		return err
	}
	keys, err := yamlNullKeys(unmarshal)
	if err != nil {
		return err
	}
	if err := applyNulls(&p.Set, keys); err != nil {
		return err
	}
	*st = Step(p)
	return nil
}

// UnmarshalJSON implements json.Unmarshaler (see the null handling above).
func (in *Injection) UnmarshalJSON(b []byte) error {
	type plain Injection
	var p plain
	if err := decodeStrictJSON(b, &p); err != nil {
		return err
	}
	keys, err := jsonNullKeys(b)
	if err != nil {
		return err
	}
	if err := applyNulls(&p.Set, keys); err != nil {
		return err
	}
	*in = Injection(p)
	return nil
}

// UnmarshalYAML implements yaml.InterfaceUnmarshaler (see the null handling
// above).
func (in *Injection) UnmarshalYAML(unmarshal func(any) error) error {
	type plain Injection
	var p plain
	if err := unmarshal(&p); err != nil {
		return err
	}
	keys, err := yamlNullKeys(unmarshal)
	if err != nil {
		return err
	}
	if err := applyNulls(&p.Set, keys); err != nil {
		return err
	}
	*in = Injection(p)
	return nil
}

package config

import (
	"bytes"
	"encoding/json"

	"github.com/goccy/go-yaml"
)

// Marshal encodes v (a Config, a list of CameraSpec, ...) as YAML in the
// format of the configuration file.
//
// Unlike yaml.Marshal, it quotes every string value that would not read back
// as the same string: the encoder writes strings such as ".inf" or ".NaN"
// unquoted, and they then decode as "+Inf" or "NaN", silently changing a
// password or a name.
func Marshal(v any) ([]byte, error) {
	return yaml.MarshalWithOptions(v, yaml.CustomMarshaler[string](marshalString))
}

// marshalString encodes s plainly when that reads back as s, and as a
// double-quoted scalar (JSON string syntax, which YAML accepts) otherwise.
func marshalString(s string) ([]byte, error) {
	if b, err := yaml.Marshal(s); err == nil {
		b = bytes.TrimSuffix(b, []byte("\n"))
		var back string
		if !bytes.ContainsAny(b, "\n") && yaml.Unmarshal(b, &back) == nil && back == s {
			return b, nil
		}
	}
	return json.Marshal(s)
}

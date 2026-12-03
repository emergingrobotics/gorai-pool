// Package cfgval reads RDL attribute values the same way in every service.
package cfgval

import (
	"fmt"
	"strconv"
)

// Bool reads a JSON boolean or a "true"/"false" string into dst. Absent (nil)
// or "" (an unset ${VAR} substitution) leaves dst at its default.
func Bool(v any, dst *bool) error {
	switch x := v.(type) {
	case nil:
	case bool:
		*dst = x
	case string: // RDL ${VAR} substitutions arrive as strings
		if x == "" {
			return nil
		}
		b, err := strconv.ParseBool(x)
		if err != nil {
			return fmt.Errorf("%q: want true or false", x)
		}
		*dst = b
	default:
		return fmt.Errorf("want true or false")
	}
	return nil
}

package inbox

import (
	"strings"
	"testing"
)

// The time check names no field: each caller names its own.
func TestCanonicalTimeErrorsNameNoField(t *testing.T) {
	for _, value := range []string{"2026-12-10 14:00", "2026-13-40T25:00:00Z"} {
		_, err := canonicalTime(value)
		if detail := expectClass(t, err, ClassInvalidArguments).Detail; strings.Contains(detail, "_at_utc") {
			t.Fatalf("%q: detail %q names a field", value, detail)
		}
	}
}

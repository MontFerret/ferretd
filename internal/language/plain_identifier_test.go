package language

import "testing"

func TestPlainIdentifier(t *testing.T) {
	for _, name := range []string{"x", "item_20", "MixedCase"} {
		if !IsPlainIdentifier(name) {
			t.Errorf("rejected plain binding %q", name)
		}
	}

	for _, name := range []string{"", "0", "_", "x+y", "x ", "@x", "雪", "tRUE", "Null", "FOR", "retry"} {
		if IsPlainIdentifier(name) {
			t.Errorf("accepted non-plain binding %q", name)
		}
	}
}

package main

import "testing"

// The Ahoy generated header keys its pthread-key TLS bridge off __SEA__ and
// needs the sysconf/pthread-once constants even though the system headers are
// skipped.
func TestSeaTLSConfigDefines(t *testing.T) {
	p := NewPreprocessor()
	want := map[string]string{
		"__SEA__":                "1",
		"_SC_NPROCESSORS_ONLN":   "84",
		"_SC_NPROCESSORS_CONF":   "83",
		"PTHREAD_ONCE_INIT":      "0",
	}
	for name, value := range want {
		if got := p.defines[name]; got != value {
			t.Errorf("preprocessor define %s = %q, want %q", name, got, value)
		}
	}
}

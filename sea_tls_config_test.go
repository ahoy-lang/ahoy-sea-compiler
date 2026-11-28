package main

import "testing"

// The generated header keys bool/stdint and feature paths off these macros.
func TestSeaTLSConfigDefines(t *testing.T) {
	p := NewPreprocessor()
	want := map[string]string{
		"_SC_NPROCESSORS_ONLN": "84",
		"_SC_NPROCESSORS_CONF": "83",
		"PTHREAD_ONCE_INIT":    "0",
	}
	for name, value := range want {
		if got := p.defines[name]; got != value {
			t.Errorf("preprocessor define %s = %q, want %q", name, got, value)
		}
	}
}

package main

import (
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
)

func TestHasAdminKey(t *testing.T) {
	for spec, want := range map[string]bool{
		"":                           false,
		"bare-key":                   false,
		"k:viewer":                   false,
		"k:operator:ops,a:admin:adm": true,
		"k:admin":                    true,
	} {
		if got := hasAdminKey(auth.ParseKeys(spec)); got != want {
			t.Errorf("%q: got %v want %v", spec, got, want)
		}
	}
}

package main

import (
	"context"
	"testing"

	"clipvault/internal/ghome"
	"clipvault/internal/health"
	"clipvault/internal/recorder"
)

type memory map[string]string

func (m memory) Setting(_ context.Context, k string) (string, error) { return m[k], nil }
func (m memory) SetSetting(_ context.Context, k, v string) error     { m[k] = v; return nil }

// With recording off and no sign-in for Google's clips, nothing is saved, and someone has to say so.
func TestNoClips(t *testing.T) {
	m, st := memory{}, recorder.Status{State: recorder.Listening}
	check := googleClips(&ghome.Sync{Settings: m}, func() recorder.Status { return st })
	expect := func(what string, want int) {
		t.Helper()
		var got []health.Problem = check(t.Context())
		if len(got) != want {
			t.Errorf("%s: %v", what, got)
		}
	}
	expect("neither", 1)
	st.On = true
	expect("recording", 0)
	st = recorder.Status{State: recorder.Off}
	expect("no cameras set up", 0)
	st.State = recorder.Listening
	if err := ghome.Save(t.Context(), m, ghome.Account{Email: "x@example.com", Token: "aas_et/key="}); err != nil {
		t.Fatal(err)
	}
	expect("Google's clips", 0)
}

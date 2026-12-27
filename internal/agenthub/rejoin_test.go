package agenthub

import (
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// sleeper is an enrolled host whose agent holds token.
type sleeper struct {
	*testing.T
	hub       *Hub
	st        store.Store
	now       time.Time
	id, token string
}

func newSleeper(t *testing.T) *sleeper {
	h, st := newTestHub(t)
	t.Cleanup(func() { st.Close() })
	s := &sleeper{T: t, hub: h, st: st, now: time.Date(2026, 8, 7, 18, 0, 0, 0, time.UTC)}
	h.now = func() time.Time { return s.now }
	res, err := h.Enroll(t.Context(), "1234567890123456", agent.EnrollRequest{Name: "nas", Provider: "process"})
	if err != nil {
		t.Fatal(err)
	}
	s.id, s.token = res.HostID, res.AgentToken
	if err := s.beat(); err != nil {
		t.Fatal(err)
	}
	return s
}

// answer is what the control plane answers a heartbeat with: the new token.
func (s *sleeper) answer(token string) (string, error) {
	s.Helper()
	next, err := s.hub.AuthenticateHeartbeat(s.Context(), s.id, token)
	if err != nil {
		return "", err
	}
	if err := s.hub.Heartbeat(s.Context(), agent.Heartbeat{HostID: s.id}); err != nil {
		s.Fatal(err)
	}
	if next == "" {
		if next, err = s.hub.RotateToken(s.Context(), s.id, token); err != nil {
			s.Fatal(err)
		}
	}
	return next, nil
}

func (s *sleeper) beat() error {
	s.Helper()
	next, err := s.answer(s.token)
	if err == nil && next != "" {
		s.token = next
	}
	return err
}

func (s *sleeper) edit(change func(*core.Host)) {
	s.Helper()
	if _, err := s.st.(store.HostUpdater).UpdateHost(s.Context(), s.id, func(h *core.Host) error { change(h); return nil }); err != nil {
		s.Fatal(err)
	}
}

// allow is the permission to sleep, as the API gives it.
func (s *sleeper) allow() {
	s.Helper()
	s.edit(func(h *core.Host) {
		h.Sleep = &core.SleepRequest{CommandID: "s", RequestedAt: s.now, AcceptedAt: s.now}
		h.Rejoin = &core.RejoinCredential{Since: s.now}
	})
}

func (s *sleeper) offline() { s.Helper(); s.edit(func(h *core.Host) { h.State = core.HostOffline }) }

func (s *sleeper) host() core.Host {
	s.Helper()
	h, err := s.st.GetHost(s.Context(), s.id)
	if err != nil {
		s.Fatal(err)
	}
	return h
}

func (s *sleeper) refused(token string) {
	s.Helper()
	if next, err := s.answer(token); !errors.Is(err, ErrAgentUnauthorized) || next != "" {
		s.Fatalf("heartbeat: %v", err)
	}
	if err := s.hub.AuthenticateAgent(s.Context(), s.id, token); !errors.Is(err, ErrAgentUnauthorized) {
		s.Fatalf("other request: %v", err)
	}
}

func TestSleepingHostRejoinsOnce(t *testing.T) {
	for name, d := range map[string]time.Duration{"overnight": 12 * time.Hour, "weekend": 60 * time.Hour, "almost 30 days": rejoinLimit - time.Second} {
		t.Run(name, func(t *testing.T) {
			s := newSleeper(t)
			s.allow()
			s.now = s.now.Add(2 * time.Second)
			if err := s.beat(); err != nil { // It takes a moment to go down.
				t.Fatal(err)
			}
			s.offline()
			s.now = s.now.Add(d - 2*time.Second)
			old := s.token
			if d > tokenTTL {
				// Another request can be faster than the heartbeat. It must neither be
				// let in nor make the agent give up its credential.
				if err := s.hub.AuthenticateAgent(t.Context(), s.id, old); !errors.Is(err, ErrAgentMustRejoin) {
					t.Fatalf("command poll: %v", err)
				}
			}
			if err := s.beat(); err != nil || s.token == old {
				t.Fatalf("not back: %v", err)
			}
			if h := s.host(); h.State != core.HostOnline || h.Sleep != nil {
				t.Fatalf("host %+v", h)
			}
			for range 3 { // Normal rotation again.
				s.now = s.now.Add(2 * time.Second)
				if err := s.beat(); err != nil {
					t.Fatal(err)
				}
			}
			if d > tokenTTL {
				s.refused(old)
			}
			s.offline()
			s.now = s.now.Add(tokenTTL + time.Second)
			s.refused(s.token)
		})
	}
}

// The machine froze after the control plane rotated the token and before the
// agent had the answer.
func TestSleepingHostRejoinsAfterLostRotation(t *testing.T) {
	for name, d := range map[string]time.Duration{"overlap over": 6 * time.Minute, "weekend": 60 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			s := newSleeper(t)
			s.allow()
			lost, err := s.answer(s.token)
			if err != nil || lost == "" {
				t.Fatal(err)
			}
			s.offline()
			s.now = s.now.Add(d)
			old := s.token
			if err := s.beat(); err != nil || s.token == old {
				t.Fatalf("not back: %v", err)
			}
			if err := s.beat(); err != nil {
				t.Fatal(err)
			}
			s.refused(old)
		})
	}
}

// Even a credential that has not expired by itself is spent once the host has
// used the new one, unlike in an ordinary rotation.
func TestSpentRejoinCredentialHasNoOverlap(t *testing.T) {
	s := newSleeper(t)
	s.allow()
	if _, err := s.answer(s.token); err != nil { // The answer is lost.
		t.Fatal(err)
	}
	s.offline()
	s.now = s.now.Add(time.Hour)
	next, err := s.answer(s.token)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.hub.AuthenticateAgent(t.Context(), s.id, next); err != nil {
		t.Fatal(err)
	}
	s.refused(s.token)
}

func TestLostRejoinAnswerIsRepeated(t *testing.T) {
	s := newSleeper(t)
	s.allow()
	s.offline()
	s.now = s.now.Add(60 * time.Hour)
	old := s.token
	first, err := s.answer(old)
	if err != nil {
		t.Fatal(err)
	}
	s.now = s.now.Add(4 * time.Minute)
	if err := s.hub.AuthenticateAgent(t.Context(), s.id, old); !errors.Is(err, ErrAgentMustRejoin) {
		t.Fatalf("command poll with a spent credential: %v", err)
	}
	if again, err := s.answer(old); err != nil || again != first {
		t.Fatalf("another token: %t, %v", again != first, err)
	}
	s.now = s.now.Add(tokenOverlapWindow - 4*time.Minute + time.Second)
	s.refused(old)
	if _, err := s.answer(first); err != nil {
		t.Fatal(err)
	}
	audits, err := s.st.ListAudit(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	rejoins := 0
	for _, a := range audits {
		if a.Action == "rejoin_host" {
			rejoins++
		}
	}
	if rejoins != 1 {
		t.Fatalf("%d audit events", rejoins)
	}
}

func TestConcurrentRejoinsGetOneToken(t *testing.T) {
	s := newSleeper(t)
	s.allow()
	s.offline()
	s.now = s.now.Add(60 * time.Hour)
	var wg sync.WaitGroup
	got := make([]string, 8)
	for n := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[n], _ = s.hub.AuthenticateHeartbeat(t.Context(), s.id, s.token)
		}()
	}
	wg.Wait()
	for _, token := range got {
		if token != "" && token != got[0] {
			t.Fatal("two tokens for one credential")
		}
	}
	if err := s.hub.AuthenticateAgent(t.Context(), s.id, got[0]); err != nil {
		t.Fatal(err)
	}
}

// A wake that comes too late is an incident, but the host can still come back.
func TestHostRejoinsAfterFailedWake(t *testing.T) {
	s := newSleeper(t)
	s.allow()
	s.offline()
	s.now = s.now.Add(60 * time.Hour)
	s.edit(func(h *core.Host) {
		h.WakeAttempt = &core.WakeAttempt{RequestedAt: s.now, Deadline: s.now}
		if !h.DropFailedWake(s.now) || h.Sleep != nil {
			t.Error("the wake did not count as failed")
		}
	})
	s.now = s.now.Add(time.Hour)
	if err := s.beat(); err != nil {
		t.Fatal(err)
	}
}

func TestRejoinIsRefused(t *testing.T) {
	const weekend = 60 * time.Hour
	for name, sleep := range map[string]func(*sleeper){
		"ordinary offline host": func(s *sleeper) { s.offline(); s.now = s.now.Add(tokenTTL + time.Second) },
		"permission not given": func(s *sleeper) {
			s.edit(func(h *core.Host) { h.Sleep = &core.SleepRequest{CommandID: "s", RequestedAt: s.now} })
			s.offline()
			s.now = s.now.Add(weekend)
		},
		"30 days": func(s *sleeper) { s.allow(); s.offline(); s.now = s.now.Add(rejoinLimit) },
		"stayed awake, then went offline": func(s *sleeper) {
			s.allow()
			s.now = s.now.Add(2 * time.Minute)
			if err := s.beat(); err != nil {
				s.Fatal(err)
			}
			s.offline()
			s.now = s.now.Add(weekend)
		},
		"woke, then went offline": func(s *sleeper) {
			s.allow()
			s.offline()
			s.now = s.now.Add(time.Hour)
			if err := s.beat(); err != nil {
				s.Fatal(err)
			}
			s.offline()
			s.now = s.now.Add(weekend)
		},
		"revoked": func(s *sleeper) {
			s.allow()
			s.offline()
			s.now = s.now.Add(weekend)
			if _, err := s.hub.RevokeHostCredentials(s.Context(), s.id); err != nil {
				s.Fatal(err)
			}
		},
		"revoked after it was used": func(s *sleeper) {
			s.allow()
			s.offline()
			s.now = s.now.Add(weekend)
			if _, err := s.answer(s.token); err != nil {
				s.Fatal(err)
			}
			if _, err := s.hub.RevokeHostCredentials(s.Context(), s.id); err != nil {
				s.Fatal(err)
			}
		},
		"archived": func(s *sleeper) {
			s.allow()
			s.offline()
			s.now = s.now.Add(weekend)
			if _, err := s.st.(store.HostArchiver).ArchiveHost(s.Context(), s.id, "", s.now); err != nil {
				s.Fatal(err)
			}
		},
		"older credential": func(s *sleeper) {
			old := s.token
			for range 2 {
				if err := s.beat(); err != nil {
					s.Fatal(err)
				}
			}
			s.token = old
			s.allow()
			s.offline()
			s.now = s.now.Add(weekend)
		},
		"credential before a rotation that arrived": func(s *sleeper) {
			old := s.token
			if err := s.beat(); err != nil {
				s.Fatal(err)
			}
			if err := s.hub.AuthenticateAgent(s.Context(), s.id, s.token); err != nil {
				s.Fatal(err)
			}
			s.token = old
			s.allow()
			s.offline()
			s.now = s.now.Add(weekend)
		},
		"credential had expired before": func(s *sleeper) {
			s.now = s.now.Add(tokenTTL + time.Second)
			s.allow()
			s.offline()
			s.now = s.now.Add(weekend)
		},
		"control plane clock set back": func(s *sleeper) {
			s.allow()
			s.offline()
			s.edit(func(h *core.Host) { h.Rejoin = &core.RejoinCredential{Since: s.now.Add(weekend + time.Hour)} })
			s.now = s.now.Add(weekend)
		},
		"another host's credential": func(s *sleeper) {
			res, err := s.hub.Enroll(s.Context(), "1234567890123456", agent.EnrollRequest{Name: "other", Provider: "process"})
			if err != nil {
				s.Fatal(err)
			}
			s.token = res.AgentToken
			s.allow()
			s.offline()
			s.now = s.now.Add(weekend)
		},
		"forged": func(s *sleeper) {
			s.allow()
			s.offline()
			s.now = s.now.Add(weekend)
			s.token = s.token[:len(s.token)-1] + map[bool]string{true: "A", false: "B"}[s.token[len(s.token)-1] != 'A']
		},
		"legacy format": func(s *sleeper) {
			expires := s.now.Add(time.Hour).Unix()
			s.token = strconv.FormatInt(expires, 10) + "." + s.hub.legacyTokenSignature(s.id, expires)
			s.edit(func(h *core.Host) { h.TokenGeneration, h.PreviousTokenGeneration = 0, 0 })
			s.allow()
			s.offline()
			s.now = s.now.Add(weekend)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSleeper(t)
			sleep(s)
			s.refused(s.token)
		})
	}
}

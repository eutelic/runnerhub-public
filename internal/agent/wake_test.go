package agent

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/provider"
)

func TestMagicPacketBytesAndDestinations(t *testing.T) {
	cidr := func(v string) net.Addr {
		ip, network, err := net.ParseCIDR(v)
		if err != nil {
			t.Fatal(err)
		}
		return &net.IPNet{IP: ip, Mask: network.Mask}
	}
	const up = net.FlagUp | net.FlagBroadcast
	destinations := wakeDestinations([]wakeInterface{
		{up, []net.Addr{cidr("192.168.1.20/24"), cidr("fe80::1/64"), cidr("10.1.2.3/20")}},
		{up, []net.Addr{cidr("192.168.1.21/24"), cidr("10.9.9.9/32"), cidr("10.8.8.8/31")}},
		{net.FlagBroadcast, []net.Addr{cidr("172.16.0.1/16")}},
		{net.FlagUp | net.FlagPointToPoint, []net.Addr{cidr("172.17.0.1/16")}},
		{up | net.FlagLoopback, []net.Addr{cidr("127.0.0.1/8")}},
	})
	mac, _ := net.ParseMAC("00:11:22:aa:bb:cc")
	want := "ffffffffffff" + strings.Repeat("001122aabbcc", 16)
	var sent []string
	send := func(packet []byte, to *net.UDPAddr) error {
		if got := hex.EncodeToString(packet); got != want {
			t.Errorf("packet %s", got)
		}
		sent = append(sent, to.String())
		if len(sent) == 1 {
			return errors.New("network is unreachable")
		}
		return nil
	}
	if err := broadcastWake(mac, destinations, send); err != nil {
		t.Fatalf("one failed destination failed the wake: %v", err)
	}
	if !slices.Equal(sent, []string{"255.255.255.255:9", "192.168.1.255:9", "10.1.15.255:9"}) {
		t.Fatalf("destinations %v", sent)
	}
	err := broadcastWake(mac, destinations, func([]byte, *net.UDPAddr) error { return errors.New("no route") })
	if err == nil || !strings.Contains(err.Error(), "no route") {
		t.Fatalf("total failure reported as %v", err)
	}
}

func TestExecuteWakeHost(t *testing.T) {
	for name, tc := range map[string]struct {
		spec     *WakeHostSpec
		provider string
		sendErr  error
		sent     string
		contains string
	}{
		"sent":           {&WakeHostSpec{MAC: "00:11:22:AA:BB:CC"}, "docker", nil, "00:11:22:aa:bb:cc", ""},
		"send failed":    {&WakeHostSpec{MAC: "00:11:22:aa:bb:cc"}, "docker", errors.New("no route"), "00:11:22:aa:bb:cc", "no route"},
		"bad MAC":        {&WakeHostSpec{MAC: "192.0.2.1"}, "docker", nil, "", "MAC address"},
		"no spec":        {nil, "docker", nil, "", "does not match"},
		"other provider": {&WakeHostSpec{MAC: "00:11:22:aa:bb:cc"}, "process", nil, "", "does not match"},
	} {
		t.Run(name, func(t *testing.T) {
			var sent string
			c := &Client{cfg: ClientConfig{Provider: "docker", SendWakePacket: func(_ context.Context, mac string) error {
				sent = mac
				return tc.sendErr
			}}}
			r := c.execute(t.Context(), nil, Command{ID: "c", WorkerID: "c", Type: CommandWakeHost, Provider: tc.provider, WakeHost: tc.spec})
			if sent != tc.sent || r.OK != (tc.contains == "") || !strings.Contains(r.SafeError, tc.contains) {
				t.Fatalf("sent %q, result %+v", sent, r)
			}
		})
	}
	r := (&Client{}).execute(t.Context(), nil, Command{Type: "from-the-future"})
	if r.OK || r.SafeError != "unsupported command type" {
		t.Fatalf("released agents answer an unknown command differently: %+v", r)
	}
}

func TestWakeRunsWhileCreateIsInFlight(t *testing.T) {
	prov := newBlockingTestProvider()
	woken := make(chan struct{})
	var mu sync.Mutex
	created := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/agent/heartbeat":
			w.Header().Set(CommandConcurrencyHeader, "1")
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/agent/commands":
			cmds := []Command{}
			inspectOnly := r.URL.Query().Get("inspect_only") == "1"
			if !created {
				created = true
				cmds = append(cmds, Command{ID: "c", Type: CommandCreate, WorkerID: "w", Provider: "process", Spec: &provider.WorkerSpec{WorkerID: "w"}})
			} else if inspectOnly {
				cmds = append(cmds, Command{ID: "wake", Type: CommandWakeHost, WorkerID: "wake", Provider: "process", WakeHost: &WakeHostSpec{MAC: "00:11:22:aa:bb:cc"}})
			} else {
				t.Error("polled for a mutation while the create was in flight")
			}
			_ = json.NewEncoder(w).Encode(cmds)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	var once sync.Once
	c := &Client{
		cfg: ClientConfig{ControlPlaneURL: srv.URL, Provider: "process", SendWakePacket: func(context.Context, string) error {
			once.Do(func() { close(woken) })
			return nil
		}},
		http: srv.Client(), providers: map[string]provider.Provider{"process": prov},
		hostID: "host-1", token: "tok", poll: 10 * time.Millisecond,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	select {
	case <-woken:
	case <-ctx.Done():
		t.Error("the wake waited for the create")
	}
	if prov.createDone.Load() {
		t.Error("the create finished early")
	}
	cancel()
	<-done
}

// The end of a wake must not free the slot of a running create.
func TestWakeDoesNotTakeMutationSlot(t *testing.T) {
	tracker := newCommandTracker()
	tracker.start(CommandWakeHost)
	if limit, inspectOnly, ok := tracker.pollQuery(true); !ok || inspectOnly || limit != maxConcurrentInspects {
		t.Fatalf("wake alone: limit=%d inspectOnly=%t ok=%t", limit, inspectOnly, ok)
	}
	tracker.start(CommandCreate)
	tracker.finish(CommandWakeHost)
	if limit, inspectOnly, ok := tracker.pollQuery(true); !ok || !inspectOnly || limit != maxConcurrentInspects {
		t.Fatalf("create in flight: limit=%d inspectOnly=%t ok=%t", limit, inspectOnly, ok)
	}
}

// A rolled-back control plane answers 401 to a wake result, and to the renewal
// of a wake command's lease. A refused renewal must also send no packet.
func TestUnauthorizedResultIsFatalExceptForWake(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unauthorized agent", http.StatusUnauthorized)
	}))
	defer srv.Close()
	for typ, fatal := range map[CommandType]bool{CommandWakeHost: false, CommandInspect: true, CommandHostDiagnostics: true, "unknown": true} {
		for _, leaseAttempt := range []int{0, 1} {
			var packets atomic.Int32
			c := &Client{cfg: ClientConfig{ControlPlaneURL: srv.URL, Provider: "process", SendWakePacket: func(context.Context, string) error {
				packets.Add(1)
				return nil
			}}, http: srv.Client(), hostID: "h", token: "tok"}
			tracker := newCommandTracker()
			tracker.start(typ)
			var wg sync.WaitGroup
			wg.Add(1)
			reported := false
			cmd := Command{ID: "c", WorkerID: "c", Type: typ, Provider: "process", WakeHost: &WakeHostSpec{MAC: "00:11:22:33:44:55"}, LeaseAttempt: leaseAttempt}
			c.executeLeasedCommand(t.Context(), newBlockingTestProvider(), cmd, nil, func() {}, tracker, &wg, func(error) { reported = true })
			if reported != fatal {
				t.Errorf("%s, lease attempt %d: fatal=%t, want %t", typ, leaseAttempt, reported, fatal)
			}
			if !c.hasCredentials() {
				t.Errorf("%s, lease attempt %d: credential dropped by the command itself", typ, leaseAttempt)
			}
			// Without a lease to renew, the packet goes out before the result
			// is refused. A refused renewal stops the command first.
			want := int32(0)
			if typ == CommandWakeHost && leaseAttempt == 0 {
				want = 1
			}
			if got := packets.Load(); got != want {
				t.Errorf("%s, lease attempt %d: %d wake packets, want %d", typ, leaseAttempt, got, want)
			}
		}
	}
}

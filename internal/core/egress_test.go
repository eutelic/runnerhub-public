package core

import (
	"slices"
	"strings"
	"testing"
)

func egressPool(policy string, allow ...string) RunnerPool {
	return RunnerPool{
		Name: "app", Scope: GitHubScope{Kind: ScopeRepository, Owner: "acme", Repository: "app"}, Labels: []string{"runnerhub"},
		Isolation: IsolationContainerTrusted, MaxConcurrency: 1, RunnerGroupID: 1, EgressPolicy: policy, EgressAllow: allow,
	}
}

func TestValidatePoolEgress(t *testing.T) {
	for name, tc := range map[string]struct {
		pool RunnerPool
		want string
	}{
		"legacy":         {egressPool(""), ""},
		"open":           {egressPool(EgressOpen), ""},
		"internet-only":  {egressPool(EgressInternetOnly), ""},
		"allowlist":      {egressPool(EgressInternetOnly, "192.168.1.10:5000", "10.0.0.0/8", "10.1.2.3"), ""},
		"unknown":        {egressPool("lan-only"), "unsupported egress policy"},
		"reserved":       {egressPool("untrusted-ci"), "reserved"},
		"open allowlist": {egressPool("", "10.0.0.1"), "requires the internet-only"},
		"everything":     {egressPool(EgressInternetOnly, "0.0.0.0/0"), "too broad"},
		"name":           {egressPool(EgressInternetOnly, "registry.lan:5000"), "IPv4 address or CIDR"},
		"injection":      {egressPool(EgressInternetOnly, "10.0.0.1 -j RETURN"), "IPv4 address or CIDR"},
		"port":           {egressPool(EgressInternetOnly, "10.0.0.1:0"), "invalid port"},
		"large port":     {egressPool(EgressInternetOnly, "10.0.0.1:70000"), "invalid port"},
		"IPv6":           {egressPool(EgressInternetOnly, "fd00::1"), "no IPv6"},
		"mapped IPv6":    {egressPool(EgressInternetOnly, "::ffff:10.0.0.1"), "no IPv6"},
		"loopback":       {egressPool(EgressInternetOnly, "127.0.0.1:8080"), "unicast"},
		"too many":       {egressPool(EgressInternetOnly, slices.Repeat([]string{"10.0.0.1"}, 33)...), "cannot exceed"},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateRunnerPool(tc.pool)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("err=%v, want %q", err, tc.want)
			}
		})
	}
	for _, isolation := range []IsolationMode{IsolationHostPersistent, IsolationMicroVM, IsolationVMProvider} {
		p := egressPool(EgressInternetOnly)
		p.Isolation = isolation
		if ValidateRunnerPool(p) == nil {
			t.Errorf("%s accepted a profile it cannot enforce", isolation)
		}
	}
}

func TestNormalizeEgress(t *testing.T) {
	p := egressPool(EgressOpen)
	p.EgressAllow = []string{}
	p.NormalizeEgress()
	if p.EgressPolicy != "" || p.EgressAllow != nil || p.RestrictsEgress() {
		t.Fatalf("open is not the stored default: %+v", p)
	}
	p = egressPool(EgressInternetOnly, " 192.168.1.77/24 ", "192.168.1.0/24", "10.0.0.5/32:5000")
	p.NormalizeEgress()
	if want := []string{"192.168.1.0/24", "10.0.0.5:5000"}; !slices.Equal(p.EgressAllow, want) {
		t.Fatalf("allow=%v, want %v", p.EgressAllow, want)
	}
	if !(RunnerPool{EgressPolicy: "future"}).RestrictsEgress() {
		t.Fatal("an unknown policy was treated as open")
	}
}

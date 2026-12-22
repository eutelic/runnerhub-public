package auth

import (
	"maps"
	"net/http"
	"strings"
	"testing"
)

const testViewerKey = "0123456789abcdef0123456789abcdef"

func TestAddViewerKeyGrantsOnlyViewer(t *testing.T) {
	keys := ParseKeys("admin-key:admin:a,scale-key:scaler:s")
	if err := AddViewerKey(keys, " "+testViewerKey+"\n", map[string]string{"RUNNERHUB_ENROLLMENT_TOKEN": "other", "RUNNERHUB_ADMIN_KEY": ""}); err != nil {
		t.Fatal(err)
	}
	m := New(Config{APIKeys: keys})
	for token, want := range map[string]Role{testViewerKey: RoleViewer, "admin-key": RoleAdmin, "scale-key": RoleScaler} {
		p, err := m.Authenticate(&http.Request{Header: http.Header{"Authorization": {"Bearer " + token}}})
		if err != nil || p.Role != want {
			t.Errorf("role=%v err=%v, want %v", p.Role, err, want)
		}
	}
}

// Installs without the viewer key keep working, whatever their other keys are.
func TestAddViewerKeyBlankNeverFails(t *testing.T) {
	for _, spec := range []string{"", "malformed", "short:admin", "same:admin,same:viewer", "\u00a0odd key!:admin"} {
		for _, blank := range []string{"", " \n", "\u00a0"} {
			keys := ParseKeys(spec)
			before := maps.Clone(keys)
			if err := AddViewerKey(keys, blank, map[string]string{"RUNNERHUB_ADMIN_KEY": "", "RUNNERHUB_AGENT_SECRET": "x"}); err != nil {
				t.Errorf("spec %q: %v", spec, err)
			}
			if !maps.Equal(keys, before) {
				t.Errorf("spec %q changed", spec)
			}
		}
	}
}

func TestAddViewerKeyRejectsReuseAndMalformedKeys(t *testing.T) {
	other := "admin-key:admin:a"
	for name, tc := range map[string]struct {
		spec, viewer string
		reserved     map[string]string
		want         string
	}{
		"admin key":                {spec: testViewerKey + ":admin:a", viewer: testViewerKey, want: "every other RunnerHub API key"},
		"scaler key":               {spec: other + "," + testViewerKey + ":scaler", viewer: testViewerKey, want: "every other RunnerHub API key"},
		"admin after no-break":     {spec: other + ",\u00a0" + testViewerKey + ":admin", viewer: testViewerKey, want: "every other RunnerHub API key"},
		"admin with thin spaces":   {spec: "\u2009" + testViewerKey + "\u3000:admin", viewer: testViewerKey, want: "every other RunnerHub API key"},
		"viewer padded, next line": {spec: testViewerKey + ":admin", viewer: "\u0085" + testViewerKey + "\u00a0", want: "every other RunnerHub API key"},
		"enrollment token":         {spec: other, viewer: testViewerKey, reserved: map[string]string{"RUNNERHUB_ENROLLMENT_TOKEN": testViewerKey + "\n"}, want: "RUNNERHUB_ENROLLMENT_TOKEN"},
		"agent secret":             {spec: other, viewer: testViewerKey, reserved: map[string]string{"RUNNERHUB_AGENT_SECRET": "\u00a0" + testViewerKey}, want: "RUNNERHUB_AGENT_SECRET"},
		"unlisted admin key":       {spec: other, viewer: testViewerKey, reserved: map[string]string{"RUNNERHUB_ADMIN_KEY": testViewerKey}, want: "RUNNERHUB_ADMIN_KEY"},
		"no other keys":            {viewer: testViewerKey, want: "needs an admin key"},
		"short":                    {spec: other, viewer: "tooshort", want: "at least 32"},
		"injects a role":           {spec: other, viewer: testViewerKey + ":admin", want: "at least 32"},
		"injects a key":            {spec: other, viewer: testViewerKey + ",evil", want: "at least 32"},
		"inner no-break space":     {spec: other, viewer: testViewerKey + "\u00a0x", want: "at least 32"},
	} {
		t.Run(name, func(t *testing.T) {
			keys := ParseKeys(tc.spec)
			before := maps.Clone(keys)
			err := AddViewerKey(keys, tc.viewer, tc.reserved)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), strings.TrimSpace(tc.viewer)) {
				t.Fatal("error contains the key")
			}
			if !maps.Equal(keys, before) {
				t.Fatal("a refused key changed the key list")
			}
		})
	}
}

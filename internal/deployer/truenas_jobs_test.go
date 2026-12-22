package deployer

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestRoleSetDecodesTrueNASEncodings(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      []string
		err       string
	}{
		{"list", `["APPS_READ","APPS_WRITE"]`, []string{"APPS_READ", "APPS_WRITE"}, ""},
		{"python set", `{"$set":["APPS_WRITE","APPS_READ"]}`, []string{"APPS_WRITE", "APPS_READ"}, ""},
		{"bool map", `{"APPS_WRITE":true}`, nil, "only {\"$set\""},
		{"set with sibling", `{"$set":["FULL_ADMIN"],"FULL_ADMIN":false}`, nil, "only key"},
		{"sibling first", `{"x":1,"$set":["FULL_ADMIN"]}`, nil, "only {\"$set\""},
		{"duplicate set", `{"$set":[],"$set":["FULL_ADMIN"]}`, nil, "only key"},
		{"set of non-strings", `{"$set":[{"role":"FULL_ADMIN"}]}`, nil, "must be strings"},
		{"null member", `["FULL_ADMIN",null]`, nil, "must be strings"},
		{"null in set", `{"$set":["FULL_ADMIN",null]}`, nil, "must be strings"},
		{"null set value", `{"$set":null}`, nil, "expected an array"},
		{"empty set", `{"$set":[]}`, []string{}, ""},
		{"null", `null`, nil, ""},
		{"unknown object", `{"allowlist":[{"method":"*"}]}`, nil, "only {\"$set\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r roleSet
			err := json.Unmarshal([]byte(tc.raw), &r)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("expected %q, got %v", tc.err, err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual([]string(r), tc.want) {
				t.Fatalf("got=%v err=%v", r, err)
			}
		})
	}
}

func TestAuthMeDecodesPrivilegeRoleSet(t *testing.T) {
	var me struct {
		Privilege struct {
			Roles roleSet `json:"roles"`
		} `json:"privilege"`
	}
	raw := `{"pw_name":"runnerhub_deployer","privilege":{"roles":{"$set":["APPS_READ","APPS_WRITE"]},"allowlist":[]}}`
	if err := json.Unmarshal([]byte(raw), &me); err != nil || len(me.Privilege.Roles) != 2 {
		t.Fatalf("roles=%v err=%v", me.Privilege.Roles, err)
	}
}

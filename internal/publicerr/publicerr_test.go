package publicerr

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
)

func TestDescribeHidesInternalErrors(t *testing.T) {
	dial := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("10.20.30.40:443: refused")}
	open := &fs.PathError{Op: "open", Path: "/srv/private/key", Err: errors.New("permission denied")}
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"network":        {fmt.Errorf("read queue: %w", &url.Error{Op: "Get", URL: "https://nas.example/x", Err: dial}), "read queue: " + Network},
		"file":           {fmt.Errorf("read settings: %w", open), "read settings: " + File},
		"untyped":        {errors.New("contact 10.20.30.40: open /srv/private/key"), Generic},
		"wrapped reason": {fmt.Errorf("acme/app: %w", New("GitHub is down.", dial)), "acme/app: GitHub is down."},
		"revealing wrap": {fmt.Errorf("at 10.20.30.40: %w", New("GitHub is down.", dial)), "GitHub is down."},
		"joined":         {errors.Join(fmt.Errorf("a: %w", dial), errors.New("job 4 is stuck"), open), "a: " + Network + "; job 4 is stuck; " + File},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Describe(tc.err); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDescribeKeepsFixedReasons(t *testing.T) {
	for _, reason := range []string{
		"scale set is disabled",
		`image "ghcr.io/acme/runner:24.04" is not allowlisted`,
		"requires 4 CPU, 8 GiB RAM and 20 GiB disk",
		"in a maintenance window until 2026-08-09 12:30 UTC (upgrade)",
		"/dev/kvm unavailable",
		"operation lookup failed",
		"aggregate cpu.max=2000m exceeds requested 1000m",
		"GitHub runner group additionally allows workflow acme/app/.github/workflows/ci.yml@refs/heads/main",
	} {
		if got := Describe(errors.New(reason)); got != reason {
			t.Errorf("%q became %q", reason, got)
		}
	}
}

func TestReveals(t *testing.T) {
	for _, text := range []string{
		"dial 10.1.2.3", "at [fe80::1]:443", "on ::1", "open /var/lib/x", `open C:\runner`, `mount "/data"`, "ws://nas/api",
		"docker: exit status 125: boom", `returned 500: {"message":"x"}`, "lookup nas.lan: no such host",
		"connect to nas.internal:5000 refused", "connect to nas:5000", "registry.example.com:5000 said no", `\\nas\data\x`, `\\\\nas\\data`, "~/.ssh/id_ed25519", "$HOME/x", "../x", `body {\"message\":1}`,
	} {
		if !Reveals(text) {
			t.Errorf("%q is not recognised", text)
		}
	}
}

func TestReasonLogsTheFullErrorWithoutSecrets(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	token := "ghs_" + strings.Repeat("a", 36)
	err := errors.New("GET https://user:hunter2@10.20.30.40/x: password=hunter3 " + token + " open /srv/private/key /srv/" + strings.Repeat("deep/", 30) + " " + strings.Repeat("Zm9v", 30))
	if got := Reason("test", err); got != Generic {
		t.Fatalf("reason %q", got)
	}
	for _, want := range []string{"test: ", "10.20.30.40", "/srv/private/key", "/srv/deep/deep/"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("log lacks %q: %s", want, out.String())
		}
	}
	for _, secret := range []string{"hunter2", "hunter3", token, "Zm9vZm9v"} {
		if strings.Contains(out.String(), secret) {
			t.Errorf("log holds a secret: %s", out.String())
		}
	}
	out.Reset()
	if hidden := Hide("test", errors.New("scale set is disabled")); hidden.Error() != "scale set is disabled" || out.Len() != 0 {
		t.Fatalf("fixed reason changed or logged: %v %s", hidden, out.String())
	}
}

func TestRedact(t *testing.T) {
	const secret = "s3cr3tValue"
	for _, text := range []string{
		`{"password":"` + secret + `"}`, `body {\"password\":\"` + secret + `\",\"a\":1}`, `password="a \"b\" ` + secret + `"`, `password="cut ` + secret,
		"AWS_SECRET_ACCESS_KEY=" + secret, "RUNNERHUB_TOKEN: " + secret, "Cookie: a=1; session=" + secret, `"Set-Cookie":"s=` + secret + `"`,
		"docker login --token " + secret, "x --registry-password=" + secret, "Authorization: [Bearer " + secret + "]", "Authorization: Basic " + secret,
		"map[Authorization:[Bearer " + secret + "] X-Api-Key:[" + secret + "]]", `{\"Authorization\":\"Bearer ` + secret + `\"}`,
		`Get "https://cdn.example/blob?X-Amz-Date=1&X-Amz-Signature=` + secret + `": EOF`, "https://cdn.example/b?sp=r&sig=" + secret + "&sv=1",
		`?a=1\u0026X-Amz-Signature=` + secret + `\u0026b=2`, "?a=1&amp;sig=" + secret, "?a=1&amp;amp;sig=" + secret, "?a=1&#38;sig=" + secret, "?a=1&#x26;sig=" + secret, "?a=1&amp;#038;sig=" + secret, "https%3A%2F%2Fcdn.example%2Fb%3Fa%3D1%26X-Goog-Signature%3D" + secret, "?verify=" + secret, "?a=1&cf_sign=" + secret,
		"password=" + secret + " rejected", "https://user:" + secret + "@example.com/x", "ghs_" + secret, "--token " + secret, "https://user:p/" + secret + "@host.example/x", "TOKEN_OLD: " + secret, "secret-v2=" + secret,
		"secret-key: " + secret, `{"secret-key":"` + secret + `"}`, "secret-id:" + secret, "client-secret-value: " + secret, "password-old: " + secret, "X-Token-Id: " + secret,
		"password:12.34-" + secret, "secret-key:12.34-" + secret, "acme/runner-token:1.2-" + secret, "https://u:12345/" + secret + "@h", "\x1b[31mpassword=" + secret,
		"-----BEGIN PRIVATE KEY-----\n" + secret + "\n" + secret, "MIIEvQIBADANBgkqhkiG9w0B\n" + secret + "AAAAAAAA\n-----END PRIVATE KEY-----", "1-" + strings.Repeat("a", 53) + secret,
	} {
		got := Redact(text)
		if strings.Contains(got, secret) || !strings.Contains(got, "REDACTED") {
			t.Errorf("%q became %q", text, got)
		}
		if again := Redact(got); again != got {
			t.Errorf("redacting twice changed %q to %q", got, again)
		}
	}
	for _, text := range []string{"obtain GHCR pull token: GitHub denied access", "installation token: dial tcp", "check the App's ID and private key on the server", "agent token expired",
		`image "ghcr.io/acme/token-service:1.2.3" is not allowlisted`, "ghcr.io/acme/runner-token:v1.2", "pool secrets-build: scale set disabled", "acme/api-key-rotator: run 55 failed",
		"branch feature/" + strings.Repeat("some-long-name-", 7) + "x", "https://nas.example:8443/v2/x@sha256", "token-service:1.2.3-rc.1", "timeout [10m] of rate(x[5m])"} {
		if got := Redact(text); got != text {
			t.Errorf("%q became %q", text, got)
		}
	}
	const uuid = "3f2b8c1e-9d4a-4c7b-8e21-5a6f7b8c9d0e"
	for _, separator := range []string{"-", "/"} {
		for _, part := range []string{uuid, "deadbeef01234567"} {
			if got := Redact("x " + strings.Repeat(part+separator, 8)); strings.Contains(got, part) {
				t.Errorf("chained %q became %q", part, got)
			}
		}
	}
}

func TestMaskKeepsTheRestOfTheLine(t *testing.T) {
	for line, want := range map[string]string{
		"/entrypoint.sh: line 12: jq: command not found":                         masked + ": line 12: jq: command not found",
		`{"message":"Bad credentials"}`:                                          `{"message":"Bad credentials"}`,
		"10:11:12: starting":                                                     "10:11:12: starting",
		"[10:11:12] contact 10.9.8.7:443 failed":                                 "[10:11:12] contact " + masked + " failed",
		`open "/srv/John Doe/key": denied`:                                       `open "` + masked + `": denied`,
		"Http response code: Unauthorized from 'POST https://api.example.com/x'": "Http response code: Unauthorized from '" + masked + "'",
		"connect to nas:5000 refused":                                            "connect to " + masked + " refused",
		`copy \\nas\data\x to C:\y and ~/.ssh/id`:                                "copy " + masked + " to " + masked + " and " + masked,
		"open /srv/John Doe/key: denied":                                         "open " + masked + ": denied",
		"\x1b[31m/srv/x\x1b[0m is missing":                                       masked + " is missing",
		"[1;32m10.9.8.7 is down":                                                 masked + " is down",
		"pull from 10.9.8.7 image acme/runner:1.2.3 failed":                      "pull from " + masked + " image acme/runner:1.2.3 failed",
		"copy /srv/x to acme/runner failed":                                      "copy " + masked + " to acme/runner failed",
		"GET https://h/x returned text/html":                                     "GET " + masked + " returned text/html",
		"GET https://h/x got text/html":                                          "GET " + masked + " got text/html",
		"open /srv/John Doe/key to a/b":                                          "open " + masked + " to a/b",
		"timeout [10m] of rate(x[5m])":                                           "timeout [10m] of rate(x[5m])",
		"[1m[31m/srv/x\x1b[0m":                                                   masked,
		"copy /srv/x to y failed":                                                "copy " + masked + " to y failed",
		"10:11:12:13::1 is down":                                                 masked + " is down",
	} {
		if got := Mask(line); got != want {
			t.Errorf("%q became %q, want %q", line, got, want)
		}
	}
}

func TestLogTextIsBounded(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	LogText("test", strings.Repeat("a b ", 1<<18))
	if out.Len() > 5000 {
		t.Fatalf("%d bytes", out.Len())
	}
}

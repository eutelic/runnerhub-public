// Package publicerr keeps internal error text out of the audit log, stored
// statuses and API responses, which viewers can read. Errors from the network,
// the disk, the database and commands can name addresses and server paths or
// quote raw output. They belong in the server log; readers get a fixed reason.
package publicerr

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

// The reasons for errors that do not bring their own.
const (
	Generic  = "RunnerHub could not finish this step; see the RunnerHub server log"
	Network  = "RunnerHub could not reach a service it needs; check its network connection, then see the RunnerHub server log"
	File     = "RunnerHub could not use a file on its server; see the RunnerHub server log"
	Database = "RunnerHub could not read or save its data; see the RunnerHub server log"
	Command  = "a command failed on the RunnerHub server; see the RunnerHub server log"
)

// Reasoner is an error that has its own fixed text for viewers.
type Reasoner interface {
	error
	PublicReason() string
}

// Error shows only its reason. The cause stays reachable for errors.Is and
// errors.As.
type Error struct {
	reason string
	cause  error
}

// New returns an error that shows reason and hides cause, which may be nil.
func New(reason string, cause error) *Error { return &Error{reason, cause} }

func (e *Error) Error() string        { return e.reason }
func (e *Error) Unwrap() error        { return e.cause }
func (e *Error) PublicReason() string { return e.reason }

// Reason returns the text of err for viewers. When that hides anything, the
// full error goes to the server log, with known secrets redacted.
func Reason(action string, err error) string {
	reason := Describe(err)
	if reason != err.Error() {
		Log(action, err)
	}
	return reason
}

// Hide is Reason for an error that is passed on.
func Hide(action string, err error) error {
	if err == nil {
		return nil
	}
	if reason := Reason(action, err); reason != err.Error() {
		return New(reason, err)
	}
	return err
}

// Log writes err to the server log with known secrets redacted.
func Log(action string, err error) { LogText(action, err.Error()) }

// LogText is Log for error text that arrived from elsewhere.
func LogText(action, text string) {
	// Output can be huge, and redacting it takes time.
	text = Redact(text[:min(len(text), 16<<10)])
	if len(text) > 4096 {
		text = text[:4096]
	}
	log.Printf("%s: %q", action, text)
}

// Describe returns text for err that is safe to show. An error that is already
// fixed text is returned unchanged. Otherwise the internal part is replaced by
// a reason, and the text around it, which says what RunnerHub was doing, stays.
// Known secrets are always redacted, because text without an address or a path
// can still quote one.
func Describe(err error) string { return Redact(describe(err)) }

func describe(err error) string {
	full := err.Error()
	inner, reason := internal(err)
	if inner == nil {
		if Reveals(full) {
			if joined := describeJoined(err, full); joined != "" {
				return joined
			}
			return Generic
		}
		return full
	}
	if joined := describeJoined(err, full); joined != "" {
		return joined
	}
	if text := inner.Error(); text != "" {
		if public := strings.Replace(full, text, reason, 1); strings.Contains(full, text) && !Reveals(public) {
			return public
		}
	}
	return reason
}

// describeJoined describes each error of an errors.Join separately.
func describeJoined(err error, full string) string {
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return ""
	}
	var texts, public []string
	for _, e := range joined.Unwrap() {
		texts = append(texts, e.Error())
		if reason := describe(e); len(public) == 0 || public[len(public)-1] != reason {
			public = append(public, reason)
		}
	}
	if strings.Join(texts, "\n") != full {
		return ""
	}
	return strings.Join(public, "; ")
}

// Internal reports whether err comes from the network, the disk, the database,
// a command or an upstream service, whatever its text says.
func Internal(err error) bool {
	inner, _ := internal(err)
	return inner != nil
}

func internal(err error) (error, string) {
	var reasoner Reasoner
	if errors.As(err, &reasoner) {
		return reasoner, reasoner.PublicReason()
	}
	// url.Parse also returns *url.Error, about text that someone typed.
	var request *url.Error
	if errors.As(err, &request) && request.Op != "parse" {
		return request, Network
	}
	var operation *net.OpError
	if errors.As(err, &operation) {
		return operation, Network
	}
	var lookup *net.DNSError
	if errors.As(err, &lookup) {
		return lookup, Network
	}
	var path *fs.PathError
	if errors.As(err, &path) {
		return path, File
	}
	var link *os.LinkError
	if errors.As(err, &link) {
		return link, File
	}
	var start *exec.Error
	if errors.As(err, &start) {
		return start, Command
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit, Command
	}
	// Named by type, so that agents do not link the database driver.
	var coded interface {
		error
		Code() int
	}
	if errors.As(err, &coded) && fmt.Sprintf("%T", coded) == "*sqlite.Error" {
		return coded, Database
	}
	return nil, ""
}

// address matches addresses, and path matches server paths.
var (
	address = regexp.MustCompile(`(?i)` + strings.Join([]string{
		`[a-z][a-z0-9+.-]*://`,                                                    // URL
		`\b\d{1,3}(?:\.\d{1,3}){3}\b`,                                             // IPv4
		`\b(?:[0-9a-f]{1,4}:){3,}[0-9a-f]{0,4}`,                                   // IPv6 or MAC
		`(?:^|[\s\["'(])[0-9a-f:]*::[0-9a-f]`,                                     // short IPv6
		`(?:^|[^a-z0-9_./-])(?:[a-z0-9-]+\.)+[a-z][a-z0-9-]*:\d{1,5}\b`,           // host.name:port, not an image tag
		`\b(?:to|host|at|from|reach|connect|contact)\s+[a-z][a-z0-9-]*:\d{2,5}\b`, // host:port
		`\b[a-z0-9-]+\.(?:internal|local|lan|home|localdomain|corp|intranet)\b`,   // private name
	}, "|"))
	path = regexp.MustCompile(`(?i)` + strings.Join([]string{
		before + `/[a-z0-9_.-]+`,                          // absolute path
		before + `(?:~[a-z0-9_-]*|\.{1,2}|\$\{?home\}?)/`, // path from a home or working directory
		`\b[a-z]:[\\/]`,                                   // Windows path
		`\\\\[a-z0-9._$-]+\\`,                             // Windows share
	}, "|"))
)

// output matches text that comes with raw output from elsewhere.
var output = regexp.MustCompile(`(?i)` + strings.Join([]string{
	`\bdial (?:tcp|udp|unix)|no such host|\bconnection refused`, // network error
	`\bexit status \d|\bsignal: `,                               // command output follows
	`\{\s*\\*"[a-z]|<!doctype|<html`,                            // response body
}, "|"))

// clock matches a time of day, which looks like the start of an IPv6 address.
var clock = regexp.MustCompile(`(^|[\sT\[(])\d{1,2}:\d{2}:\d{2}(?:[.,]\d+)?Z?([:\])]?(?:\s|$))`)

// Terminal colour codes, with and without their escape character. Text such as
// [10m] is a duration.
var (
	escapeCode = regexp.MustCompile(`\x1b\[[0-9;?]*[@-~]`)
	bareCode   = regexp.MustCompile(`(?:\[[0-9;]{1,8}m)+([^\]]|$)`)
)

// StripColor removes terminal colour codes. The last letter of a code would
// hide the start of what follows.
func StripColor(text string) string {
	return bareCode.ReplaceAllString(escapeCode.ReplaceAllString(text, ""), "$1")
}

// before is what can stand in front of a path.
const before = `(?:^|[\s"'` + "`" + `=(:;,|\[{<>])`

// Reveals reports whether text looks like it names an address or a server path,
// or quotes a command's output or a response body.
func Reveals(text string) bool {
	return reveals(text) || output.MatchString(text)
}

func reveals(text string) bool {
	text = StripColor(strings.ReplaceAll(text, "/dev/kvm", "KVM"))
	text = clock.ReplaceAllString(text, "${1}time${2}")
	return address.MatchString(text) || path.MatchString(text)
}

var (
	quoted   = regexp.MustCompile(`"[^"]*"|'[^']*'`)
	word     = regexp.MustCompile(`[^\s"']+`)
	hostPort = regexp.MustCompile(`(?i)(\b(?:to|host|at|from|reach|connect|contact)\s+)[a-z][a-z0-9-]*:\d{2,5}\b`)
	// afterPath are words that follow a path rather than belong to it.
	afterPath = regexp.MustCompile(`(?i)^(?:to|in|on|for|and|or|from|at|as|with|by|of|is|image|returned|failed)$`)
)

const (
	masked = "[address or path]"
	// Mask first puts these in the place of what it hides.
	maskedPath, maskedAddress, colon = "\x01", "\x02", "\x03"
)

var unmarked = strings.NewReplacer(maskedPath, "", maskedAddress, "", colon, "")

// Mask replaces the addresses and paths in one line of output, and keeps the
// rest of it. It does not redact secrets.
func Mask(line string) string {
	line = unmarked.Replace(StripColor(line))
	// A quoted path can hold spaces.
	line = quoted.ReplaceAllStringFunc(line, func(match string) string {
		if reveals(match[1 : len(match)-1]) {
			return match[:1] + maskedAddress + match[len(match)-1:]
		}
		return match
	})
	line = hostPort.ReplaceAllString(line, "${1}"+maskedAddress)
	line = clock.ReplaceAllStringFunc(line, func(match string) string { return strings.ReplaceAll(match, ":", colon) })
	line = word.ReplaceAllStringFunc(line, func(match string) string {
		if !reveals(match) {
			return match
		}
		mark := maskedPath
		if address.MatchString(match) {
			mark = maskedAddress
		}
		return mark + punctuation(match)
	})
	line = strings.ReplaceAll(maskPathRests(line), colon, ":")
	if reveals(line) { // Something that only the whole line shows.
		return masked
	}
	return strings.NewReplacer(maskedPath, masked, maskedAddress, masked).Replace(line)
}

// punctuation returns what ends a word but does not belong to it.
func punctuation(word string) string {
	return word[len(strings.TrimRight(word, ":,;.)]}")):]
}

// maskPathRests removes the rest of a masked path that has spaces in it, as in
// /srv/John Doe/key: up to the next word with a slash, at most three words on.
func maskPathRests(line string) string {
	words := strings.Split(line, " ")
	for i := 0; i < len(words); i++ {
		if !strings.HasSuffix(words[i], maskedPath) {
			continue
		}
		for j := i + 1; j < len(words) && j <= i+3; j++ {
			if strings.ContainsAny(words[j], `/\`) {
				words[i] += punctuation(words[j])
				words = append(words[:i+1], words[j+1:]...)
				break
			}
			if afterPath.MatchString(words[j]) || strings.ContainsAny(words[j], `:;,"'`+maskedPath+maskedAddress) {
				break
			}
		}
	}
	return strings.Join(words, " ")
}

// Parts of the patterns below. Quotes can be escaped, in JSON inside a string.
// #nosec G101 -- these patterns find credentials; they contain none.
const (
	secretName  = `[a-z0-9_.-]*(?:token|secret|password|passwd|passphrase|api[_-]?key|private[_-]?key|access[_-]?key|jit[_-]?config)`
	secretValue = `(?:\[REDACTED[A-Z-]*\]|\\+"[^"]*(?:"|$)|"(?:\\.|[^"\\])*(?:"|$)|'[^']*(?:'|$)|[^\s,;&"']+)`
)

// SignedLink matches the secret parts of a signed download link. Registries
// redirect to such links, and errors quote them, also escaped for JSON, HTML
// or another link.
var SignedLink = regexp.MustCompile(`(?i)((?:[?&](?:amp;|#0*38;|#x0*26;)*|\\u0026|%(?:25)*(?:3f|26))(?:x-(?:amz|goog)-(?:signature|credential|security-token)|sig|signature|policy|key-pair-id|verify|cf_sign)(?:=|%(?:25)*3d))[^&\s'"\\]+`)

var secrets = []struct {
	pattern *regexp.Regexp
	repl    string
}{
	{regexp.MustCompile(`(?is)-----BEGIN .*?(?:-----END [^-]*-----|$)`), "[REDACTED-KEY]"},
	{regexp.MustCompile(`(?:[A-Za-z0-9+/=]{16,}\s+)+[A-Za-z0-9+/=]*\s*-----END [^-]*-----`), "[REDACTED-KEY]"}, // Its start was cut off.
	{regexp.MustCompile(`(?i)(authorization\\*["']?\s*[:=]\s*(?:\[?\\*["'])?)(?:\[REDACTED\]|\[?[^\r\n"'\]\\]+)`), "${1}[REDACTED]"},
	{regexp.MustCompile(`(?i)(cookie\\*["']?\s*[:=]\s*)[^\r\n]+`), "${1}[REDACTED]"},
	{regexp.MustCompile(`(?i)(bearer\s+)[a-z0-9._~+/=-]+`), "${1}[REDACTED]"},
	{regexp.MustCompile(`(?i)(?:github_pat_|gh[pousr]_)[a-z0-9_]{6,}`), "[REDACTED]"},
	{regexp.MustCompile(`\b(?:(?:AKIA|ASIA)[0-9A-Z]{16}|(?:glpat-|dckr_pat_|npm_|xox[abprs]-|vcp_)[A-Za-z0-9_-]{12,}|\d+-[A-Za-z0-9]{64})\b`), "[REDACTED]"},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`), "[REDACTED-JWT]"},
	{regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^\s/'"@]*@`), "${1}[REDACTED]@"},
	{SignedLink, "${1}[REDACTED]"},
	{regexp.MustCompile(`(?i)((?:^|\s)--?` + secretName + `[a-z0-9_-]*\s+)` + secretValue), "${1}[REDACTED]"},
}

var (
	// The parts are the name, its ending, the separator and the value.
	namedSecret = regexp.MustCompile(`(?i)(` + secretName + `)([a-z0-9_-]*)(\\*["']?\s*[=:]\s*)(` + secretValue + `)`)
	// proseAfterName are the first words of errors after text such as
	// "get an installation token: ". They are not secrets.
	proseAfterName = regexp.MustCompile(`(?i)^(?:a|an|the|no|not|runnerhub|github|truenas|dial|lookup|get|post|open|read|write|connect|context|unexpected|invalid|malformed|missing|failed|cannot|could|exit|signal|eof|http|json|x509|tls|net/http|database|crypto/rand):?$`)
	// proseAfterID are the first words after the ID of a pool or a repository,
	// as in "secrets-build: scale set disabled".
	proseAfterID = regexp.MustCompile(`^(?:scale|run|pool|runner|worker|job|workflow|image)$`)
	// Images such as token-service:1.2.3 and acme/runner-token:1.2.3.
	serviceEnding = regexp.MustCompile(`^s?-(?:service|server|api|app|operator|controller|proxy|manager|rotator|broker|agent|worker|gateway|webhook)$`)
	serviceTag    = regexp.MustCompile(`^(?:v?\d+(?:\.\d+){1,3}(?:-[a-z0-9.]{1,16})?|latest)$`)
	imageTag      = regexp.MustCompile(`^(?:v?\d+(?:\.\d+){1,3}|latest)$`)
	// A password in a URL can hold a slash. After a name with a dot, digits
	// before the slash are taken for a port.
	slashPassword = regexp.MustCompile(`://[^\s/'"@:]*:[^\s'"@]*@`)
	hostWithPort  = regexp.MustCompile(`^://(?:[^:]*\.[^:]*|localhost):\d{1,5}/`)
)

var longToken = regexp.MustCompile(`[A-Za-z0-9+/_=-]{96,}`)

// Redact removes known secret shapes from text, for the log and for viewers.
func Redact(text string) string {
	text = StripColor(text)
	for _, secret := range secrets {
		text = secret.pattern.ReplaceAllString(text, secret.repl)
	}
	text = slashPassword.ReplaceAllStringFunc(text, func(match string) string {
		if hostWithPort.MatchString(match) {
			return match
		}
		return "://[REDACTED]@"
	})
	text = redactNamed(text)
	return longToken.ReplaceAllStringFunc(text, func(match string) string {
		if strings.HasPrefix(strings.TrimLeft(match, "="), "/") {
			return match // A long path.
		}
		if longName(match) {
			return match
		}
		return "[REDACTED-LONG-TOKEN]"
	})
}

// redactNamed redacts what follows the name of a secret.
func redactNamed(text string) string {
	var out strings.Builder
	end := 0
	for _, at := range namedSecret.FindAllStringSubmatchIndex(text, -1) {
		ending, separator, value := text[at[4]:at[5]], text[at[6]:at[7]], text[at[8]:at[9]]
		out.WriteString(text[end:at[8]])
		end = at[9]
		image := separator == ":" && (serviceEnding.MatchString(ending) && serviceTag.MatchString(value) ||
			ending == "" && at[0] > 0 && text[at[0]-1] == '/' && imageTag.MatchString(value))
		prose := separator == ": " && (proseAfterName.MatchString(value) ||
			strings.HasPrefix(strings.TrimPrefix(ending, "s"), "-") && proseAfterID.MatchString(value))
		if image || prose {
			out.WriteString(value)
		} else {
			out.WriteString("[REDACTED]")
		}
	}
	return out.String() + text[end:]
}

var hexPart = regexp.MustCompile(`^[0-9a-f]{8,}$`)

// longName reports whether text is made of short lower-case words, like a
// branch name. Random text of this length has upper case, no separators, or
// parts that mix letters and digits.
func longName(text string) bool {
	if strings.ContainsAny(text, "+=") || strings.ToLower(text) != text {
		return false
	}
	mixed := 0
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune("/_-", r) }) {
		if len(part) > 24 || hexPart.MatchString(part) {
			return false
		}
		if strings.ContainsAny(part, "0123456789") {
			mixed++
		}
	}
	return mixed <= 3
}

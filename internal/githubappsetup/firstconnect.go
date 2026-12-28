package githubappsetup

import (
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// connectNotice says what choosing repositories on GitHub leads to, before
// the user does it. The dashboard connects them without asking again.
const connectNotice = `On GitHub, choose <strong>Only select repositories</strong> and pick the private ones that should use this RunnerHub. It connects them for you when you sign in. Leave out any that another RunnerHub already serves, or the two will compete for the same jobs.`

const (
	// FirstConnectTTL is how long after setup the dashboard may connect the
	// chosen repositories by itself.
	FirstConnectTTL  = time.Hour
	firstConnectFile = "first-connect"
)

// FirstConnect is the one-time permission to connect the repositories the user
// picks on GitHub right after creating the App. Setup writes it with the App;
// it survives the restart that loads the App, and ends when used or expired.
// It holds no secret and grants no access: callers must still authorize the
// request like any other that connects a repository.
type FirstConnect struct {
	Dir string
	Now func() time.Time // nil means time.Now
}

func (f FirstConnect) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

// Pending reports whether the permission is still unused and in time. Anything
// unexpected about the file counts as no.
func (f FirstConnect) Pending() bool {
	if f.Dir == "" {
		return false
	}
	raw, err := readRegular(filepath.Join(f.Dir, firstConnectFile))
	if err != nil {
		return false
	}
	secs, err := strconv.ParseInt(strings.TrimSuffix(string(raw), "\n"), 10, 64)
	if err != nil {
		return false
	}
	left := time.Unix(secs, 0).Sub(f.now())
	return left > 0 && left <= FirstConnectTTL+setupLinkSkew
}

// Take uses up the permission. Of several concurrent callers only one gets
// true, because only one can remove the file.
func (f FirstConnect) Take() bool {
	if !f.Pending() {
		return false
	}
	if err := os.Remove(filepath.Join(f.Dir, firstConnectFile)); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("could not use the first-connect permission: %v", err)
		}
		return false
	}
	if err := syncDir(f.Dir); err != nil {
		log.Printf("could not sync %s after connecting: %v", f.Dir, err)
	}
	return true
}

// allowFirstConnect grants the permission for an App about to be saved. Only
// convenience depends on it, so a failure does not fail the setup.
func (m *Manager) allowFirstConnect() {
	expires := strconv.FormatInt(m.cfg.Now().Add(FirstConnectTTL).Unix(), 10)
	if err := writeAtomic(m.cfg.Dir, firstConnectFile, []byte(expires+"\n")); err != nil {
		log.Printf("repositories will not be connected automatically: %v", err)
	}
}

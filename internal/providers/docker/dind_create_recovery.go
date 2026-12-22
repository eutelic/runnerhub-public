package docker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// A create request can outlive both the CLI and the provider process. Keep its
// identity separate from worker rollback state so an empty scan permits
// replay while future scans can still find a container published late.
type dindCreateIntent struct {
	Worker string `json:"worker"`
	Token  string `json:"token"`
	Role   string `json:"role"`
}

func (i dindCreateIntent) filename() string {
	return i.Token + "-" + i.Role + dindCreateIntentSuffix
}

func (i dindCreateIntent) clear(dir string) error {
	if err := os.Remove(filepath.Join(dir, i.filename())); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncAggregateDirectory(dir)
}

func (p *Provider) removeDinDCreateContainers(ctx context.Context, dir string, i dindCreateIntent) error {
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "ps", "--all", "--quiet", "--no-trunc",
		"--filter", "label="+dindStartupLabel+"="+i.Token,
		"--filter", "label=io.runnerhub.worker="+i.Worker,
		"--filter", "label=io.runnerhub.role="+i.Role,
	)
	if err != nil {
		return err
	}
	ids := strings.Fields(out)
	for _, id := range ids {
		if !detachedContainerIDPattern.MatchString(id) {
			err = errors.Join(err, errors.New("invalid Docker ID in DinD cleanup listing"))
			continue
		}
		err = errors.Join(err, p.removeWorkerContainer(ctx, id))
	}
	if err != nil || len(ids) == 0 {
		// An empty listing gives no evidence that Docker finished the create.
		return err
	}
	return i.clear(dir)
}

func (p *Provider) recoverDinDCreateIntents(ctx context.Context, dir, worker string) error {
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var result error
	for _, file := range files {
		if ctx.Err() != nil {
			return errors.Join(result, ctx.Err())
		}
		if !strings.HasSuffix(file.Name(), dindCreateIntentSuffix) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, file.Name()))
		var intent dindCreateIntent
		if err == nil {
			err = json.Unmarshal(data, &intent)
		}
		if err == nil && (strings.TrimSpace(intent.Worker) == "" ||
			!systemdTokenPattern.MatchString(intent.Token) ||
			(intent.Role != "runner" && intent.Role != "dind") || intent.filename() != file.Name()) {
			err = errors.New("invalid DinD create recovery record")
		}
		if err == nil && (worker == "" || intent.Worker == worker) {
			err = p.removeDinDCreateContainers(ctx, dir, intent)
		}
		result = errors.Join(result, err)
	}
	return result
}

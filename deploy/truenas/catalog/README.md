# TrueNAS catalog staging

This directory mirrors the files that will be submitted under
`ix-dev/community/runnerhub/` in the upstream `truenas/apps` repository.

The catalog package deliberately differs from RunnerHub's power-user Custom App
deployment:

- the agent provider is fixed to `docker`;
- the TrueNAS `midclt` provider and middleware API access are not used;
- privileged worker/DinD mode is not exposed;
- the GitHub App is created from the RunnerHub dashboard by default, using a
  one-time setup link; credentials of an existing App can instead be entered as
  masked form values, which the short-lived bootstrap container materializes
  into the app's private secrets storage;
- control and scale-set containers get only `CHOWN`, `SETGID` and `SETUID`; the
  agent gets `CHOWN`, `DAC_OVERRIDE` and `FOWNER` to hand each worker its
  credential. `test-live-start.sh` starts every rendered scenario in CI and
  repeats that hand-over, because rendering and health checks cannot show that a
  container needs more;
- the agent's state is mounted at the same path as on the host, because the host
  Docker daemon mounts files from it into workers;
- RunnerHub's agent is the only long-running container with the host Docker
  socket;
- runtime images use a versioned RunnerHub release tag rather than `latest`.

## Using the catalog app

### Before installing

Decide on the public URL you will use to open RunnerHub. Use an HTTPS address
behind a TLS reverse proxy: setup and sign-in send the admin key and session
cookies to it. Use plain HTTP only over an encrypted network such as a VPN.

RunnerHub can create
its GitHub App for you after installation (Create From Dashboard, the default).

To use a GitHub App you already created, choose Use Existing App and have its
numeric App ID, client ID, slug, client secret and private key ready. Enter your
personal GitHub account name as RunnerHub Owner: only that account can become the
administrator. The client
secret and private key are private install-form fields. RunnerHub's one-shot
bootstrap service writes them into the app's private persistent secret storage;
the long-running services consume the materialized secret files. Anyone who can
inspect containers on the host can still read the values from the stopped
bootstrap container's environment.

Switching from Use Existing App to Create From Dashboard leaves the old
github-app.pem and github-client-secret files in Secrets Storage, unused. Delete
them there and revoke them on GitHub if you no longer need that App.

### Docker access and security boundary

RunnerHub's trusted agent mounts /var/run/docker.sock so it can create,
inspect, and remove ephemeral GitHub Actions worker containers.

**Access to the Docker socket is root-equivalent access to the TrueNAS host.**
Install RunnerHub only if you intend to grant the application that authority.

The host Docker socket is not mounted into GitHub Actions workflow containers.
The catalog package also forces privileged-worker support off, so the optional
Docker-in-Docker publisher mode available in advanced/custom RunnerHub
deployments is not part of the Community catalog edition.

### TrueNAS-specific restrictions

The Community catalog package is deliberately narrower than RunnerHub's custom
TrueNAS deployment:

The provider is fixed to Docker, without TrueNAS middleware or midclt
access, self-redeployment integration, or privileged/DinD workers. Storage,
port, and resource configuration use standard TrueNAS app template helpers.

These restrictions keep the catalog package independent of the TrueNAS
management API while preserving normal trusted-container GitHub Actions jobs.

### After installing

With Create From Dashboard, open a shell in the runnerhub-control container and
run `runnerhub-setup-link`. Open the printed link and follow the steps on GitHub.
The link works for an hour; whoever opens it first can take over this RunnerHub.

Always open RunnerHub at the public URL you configured: GitHub sends you back to
that address. Sign in with GitHub. Install or select the
RunnerHub GitHub App installation, choose repositories to manage, and connect
a repository. To run a workflow, set its runs-on label to runnerhub.

No repository connection is required for the app itself to remain healthy.

### Prometheus metrics

To monitor RunnerHub with Prometheus, set Prometheus Metrics Key to a new random
key and scrape /api/v1/metrics/prometheus on the web port with that key as the
bearer token. The key can read RunnerHub but change nothing. Anyone who can
inspect containers on the host can read it from the control container's
environment. Leave the field blank to add no key.

## Before upstream submission

1. Publish the `vX.Y.Z` release as `docs/RELEASE.md` describes
   and check that all four catalog images pull without credentials. The staged
   package names `v0.1.2`.
2. Add each release image's `@sha256:...` digest to its tag in `ix_values.yaml`,
   and set `app_version` in `app.yaml` to the same tag.
3. Set `date_added` to the day of the pull request, and `lib_version` to the
   newest library upstream, with its hash from `library/hashes.yaml`. Set the
   version in `validate.sh` too, and move the `upstream` commit in
   `.github/workflows/deployment-ci.yml` to the newest one. CI checks the package
   against that commit only, so it does not notice later upstream changes.
4. Run the upstream port validator on the newest upstream commit. The staged default is 30757, last validated
   on December 29, 2026. Open upstream pull requests may claim a port before they
   merge, so check those too.
5. Test a fresh install, restart and upgrade on TrueNAS, with a real GitHub App
   and a real job.
6. Open the app request issue, then the app addition pull request. Copy only
   `ix-dev/community/runnerhub` into the fork. The upstream scripts generate
   `templates/library`; it is not committed.

Do not submit the catalog overlay while it references unpublished or private
artifacts.

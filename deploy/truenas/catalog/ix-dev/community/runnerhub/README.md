# RunnerHub

RunnerHub is a self-hosted control plane for running GitHub Actions jobs on
compute you own.

The TrueNAS Community app runs the RunnerHub control plane, Docker-backed host
agent, and optional GitHub scale-set listener. A fresh install is expected to
become healthy before any repository is connected.

**Before installing**

Decide on the public URL you will use to open RunnerHub. Use an HTTPS address
behind a TLS reverse proxy: setup and sign-in send the admin key and session
cookies to it. Use plain HTTP only over an encrypted network such as a VPN.

RunnerHub can create
its GitHub App for you after installation (Create From Dashboard, the default).

To use a GitHub App you already created, choose Use Existing App and have its
numeric App ID, client ID, slug, client secret and private key ready. The client
secret and private key are private install-form fields. RunnerHub's one-shot
bootstrap service writes them into the app's private persistent secret storage;
the long-running services consume the materialized secret files. Anyone who can
inspect containers on the host can still read the values from the stopped
bootstrap container's environment.

Switching from Use Existing App to Create From Dashboard leaves the old
github-app.pem and github-client-secret files in Secrets Storage, unused. Delete
them there and revoke them on GitHub if you no longer need that App.

**Docker access and security boundary**

RunnerHub's trusted agent mounts /var/run/docker.sock so it can create,
inspect, and remove ephemeral GitHub Actions worker containers.

**Access to the Docker socket is root-equivalent access to the TrueNAS host.**
Install RunnerHub only if you intend to grant the application that authority.

The host Docker socket is not mounted into GitHub Actions workflow containers.
The catalog package also forces privileged-worker support off, so the optional
Docker-in-Docker publisher mode available in advanced/custom RunnerHub
deployments is not part of the Community catalog edition.

**TrueNAS-specific restrictions**

The Community catalog package is deliberately narrower than RunnerHub's custom
TrueNAS deployment:

The provider is fixed to Docker, without TrueNAS middleware or midclt
access, self-redeployment integration, or privileged/DinD workers. Storage,
port, and resource configuration use standard TrueNAS app template helpers.

These restrictions keep the catalog package independent of the TrueNAS
management API while preserving normal trusted-container GitHub Actions jobs.

**After installing**

With Create From Dashboard, open a shell in the runnerhub-control container and
run cat /run/runnerhub-secrets/admin-key. Then open RunnerHub at your public URL, choose
Connect GitHub, paste the admin key and follow the steps on GitHub.

Always open RunnerHub at the public URL you configured: GitHub sends you back to
that address. Sign in with GitHub. Install or select the
RunnerHub GitHub App installation, choose repositories to manage, and connect
a repository. To run a workflow, set its runs-on label to runnerhub.

No repository connection is required for the app itself to remain healthy.

**Prometheus metrics**

To monitor RunnerHub with Prometheus, set Prometheus Metrics Key to a new random
key and scrape /api/v1/metrics/prometheus on the web port with that key as the
bearer token. The key can read RunnerHub but change nothing. Anyone who can
inspect containers on the host can read it from the control container's
environment. Leave the field blank to add no key.

<!-- x-readme:warnings:start -->

**!!! WARNING !!!**

This application can be granted additional elevated permissions beyond standard containerization protections, depending on the configuration. Use at your own risk.

The following additional privileges may be enabled from installing this application:

• Docker Socket Access

<!-- x-readme:warnings:end -->

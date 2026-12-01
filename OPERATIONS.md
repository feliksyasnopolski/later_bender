# Later, Bender operations

This is the authoritative operational guide for this repository. It describes
the current deployment system, not the historical files that remain in the
tree for application/build context.

## Validation

The complete backend gate is run from `backend/`:

```sh
bin/ci
```

It runs setup, RSpec, generated OpenAPI drift validation, RuboCop, MCP tests,
the MCP TypeScript build, bundler-audit, and Brakeman. The individual commands
are:

```sh
bundle exec rspec
bundle exec rake openapi:check
bin/rubocop
bin/bundler-audit
bin/brakeman --quiet --no-pager --exit-on-warn --exit-on-error
npm --prefix ../mcp test
npm --prefix ../mcp run build
```

This runner is the repository's CI command, but the current GitHub Actions
workflows only publish backend and MCP images; they do not invoke `bin/ci`.
Treat `bin/ci` as a required pre-push gate. Frontend Playwright is likewise
not part of the current GitHub Actions workflows.

The MCP component can also be checked directly from `mcp/`:

```sh
npm test
npm run build
```

The frontend is a separate Vue/Vite component. From `frontend/`:

```sh
npm ci
npm run build
PLAYWRIGHT_USERNAME=... PLAYWRIGHT_PASSWORD=... npm run test:e2e
```

Use `npm run test:e2e:headed` when visual diagnosis is needed. Playwright
starts a local Rails API on port 3100 and Vite on port 5173; credentials are
local operator inputs and must not be committed.

## Production ownership and access

Production is a single-node ARM64 MicroK8s cluster. Application deployment
configuration belongs to the sibling GitOps checkout at:

```text
/Users/felix/rails/gitops/apps/later-bender
```

The source repository owns application code and image publication. The GitOps
checkout owns Helm values and cluster deployment state. There is no automatic
GitOps reconciler in this path: authorized operators apply the chart directly
from the GitOps checkout.

Use the dedicated kubeconfig; do not rely on the default Kubernetes context:

```sh
export KUBECONFIG="$HOME/.kube/oracle-microk8s"
kubectl get nodes
kubectl -n later-bender get pods
helm -n later-bender status later-bender
```

The cluster API is the Oracle host at `193.123.38.157:16443`. PostgreSQL is
host-managed and private. Elasticsearch is a private, disposable derived
index; canonical PostgreSQL and Active Storage File bytes are not disposable.
Redis is also private, single-instance, and disposable: it carries only
cross-process SSE invalidation hints and is not canonical storage. It is
deployed independently by the shared-infra Helm chart, so its lifecycle and
endpoint are not coupled to any one application.

The backend receives Redis through `REDIS_URL`, supplied in its out-of-band
runtime Secret. The standalone chart supplies the in-cluster endpoint
`redis://redis.shared-infra.svc.cluster.local:6379/0`; a managed Redis
migration only needs each consumer's configuration to supply a different URL.
Redis has no persistence, HA, cluster, or Sentinel configuration because losing
it only loses transient invalidations; the browser converges by reconnecting
and refetching canonical HTTP state.

Verify Redis with:

```sh
helm -n shared-infra status redis
kubectl -n shared-infra get deployment/redis pod -l app.kubernetes.io/name=redis
kubectl -n shared-infra get service redis
kubectl -n shared-infra exec deployment/redis -- redis-cli ping
kubectl -n later-bender exec deployment/later-bender-later-bender -- sh -c 'test -n "$REDIS_URL" && printf "%s\\n" "$REDIS_URL"'
```

## Image publication and deployment

### Source-controlled Code Mode library sync

`mcp/libraries/lb.js` is the canonical standard Code Mode library source.
`backend/config/standard_library/lb.js` is its byte-for-byte packaged copy;
the MCP library test checks they stay identical. The backend Docker build
context is `backend/`, and its `COPY . .` includes the packaged path. The Rails
database copy is user-owned and is not overwritten by seeds or schema changes.
After publishing and deploying an image that contains the desired source,
explicitly sync one user's `lb` record by running in the backend pod:

```sh
kubectl -n later-bender exec deployment/later-bender-later-bender -- \
  env USER_ID=<owner-id> EXPECTED_REVISION=<current-revision-or-0-for-create> \
  bundle exec rake model_libraries:sync_standard
```

The task requires both values, locks the named user's row, checks the exact
revision, and preserves the prior source as a version before updating. Inspect
`library_load({name:"lb"})` after an authorized sync. Do not run this as part of
deployment automatically: the owner and current revision must be selected
deliberately. This command is not part of deployment automation and must not
be run until the owner and current revision have been inspected deliberately.

Push application changes to `master` only after the relevant local checks
pass. These workflows build ARM64 immutable full-SHA images and publish them
to GHCR:

- `.github/workflows/publish-backend.yml` publishes `ghcr.io/feliksyasnopolski/later_bender:sha-<full-commit-sha>` from `backend/`.
- `.github/workflows/publish-mcp.yml` publishes `ghcr.io/feliksyasnopolski/later-bender-mcp:sha-<full-commit-sha>` from `mcp/`.

Verify the workflow completed and the exact tag exists before changing GitOps
values. If an authorized operator must publish manually, use an approved GHCR
credential without recording it:

```sh
docker login ghcr.io
docker build --platform linux/arm64 -t ghcr.io/feliksyasnopolski/later_bender:sha-<full-sha> backend
docker push ghcr.io/feliksyasnopolski/later_bender:sha-<full-sha>
docker build --platform linux/arm64 -t ghcr.io/feliksyasnopolski/later-bender-mcp:sha-<full-sha> mcp
docker push ghcr.io/feliksyasnopolski/later-bender-mcp:sha-<full-sha>
```

Update only the corresponding immutable tags in
`/Users/felix/rails/gitops/apps/later-bender/values.yaml`, review the GitOps
diff, then apply from the GitOps checkout:

```sh
cd /Users/felix/rails/gitops
export KUBECONFIG="$HOME/.kube/oracle-microk8s"
helm upgrade --install later-bender apps/later-bender --namespace later-bender --wait --timeout 5m
kubectl -n later-bender rollout status deployment/later-bender-later-bender --timeout=120s
kubectl -n later-bender rollout status deployment/later-bender-later-bender-mcp --timeout=120s
```

The runtime Secret `later-bender-runtime` and the private image pull Secret
`later-bender-ghcr` are created out of band. Never commit their values. The
chart owns the backend, MCP adapter, Traefik ingress/certificates,
Elasticsearch, and retained Active Storage volumes.

LB-80 Workspace execution adds one host-owned service outside Kubernetes. The
runner source is under `runner/`; it uses the host Docker daemon and stores
transient state under `/var/lib/later-bender/workspaces`. Rails reaches it via
`WORKSPACE_RUNNER_URL` with the out-of-band `workspace-runner-token` Secret
key. Rails/MCP pods must not receive Docker or containerd sockets. Keep the
runner on an isolated listener/network. The host service creates the
`later-bender-workspaces` bridge, applies the `DOCKER-USER` and bridge-input
egress policy from `runner/network-policy.sh`, and disables IPv6 in Workspace
containers. Public IPv4 egress is allowed; host, private, Kubernetes,
database, Elasticsearch, and other-Workspace destinations are denied. The
runner and the `workspaces:reap` CronJob independently reap expired state.
Disk quota remains a documented soft limit; do not represent it as a hard
enforcement boundary.

## Deployment verification

Confirm the deployed images and health endpoints, not just Helm success:

```sh
kubectl -n later-bender get deploy later-bender-later-bender later-bender-later-bender-mcp \
  -o jsonpath='{range .items[*]}{.metadata.name}{" => "}{.spec.template.spec.containers[0].image}{"\\n"}{end}'
curl -fsS https://lb-api.felix.pp.ua/up
curl -fsS https://lb-mcp.felix.pp.ua/health
```

Canonical production endpoints are:

- API: `https://lb-api.felix.pp.ua`
- MCP: `https://lb-mcp.felix.pp.ua/mcp`
- Frontend: `https://laterbender.pages.dev`

The frontend is hosted by Cloudflare Pages. This repository contains its
source and build configuration but no Pages deployment workflow or credentials.
The Pages build uses `npm run build` in `frontend/`, emits `frontend/dist`,
and must set `VITE_API_BASE_URL` to the public Rails API origin. Use the
authorized Cloudflare Pages project/deployment mechanism; do not add hosting
credentials to this repository.

## Remote Agent releases

Run the release tasks in the Rails environment as an operator. There is one
active target for the entire fleet. Use the public, versioned `manifest.json`
URL from the signed GitHub release, without a query string or credentials.

```sh
MANIFEST_URL='https://github.com/<owner>/<repo>/releases/download/vX.Y.Z/manifest.json' bundle exec rake remote_agents:release:publish
bundle exec rake remote_agents:release:status
bundle exec rake remote_agents:release:withdraw
```

Upgrade Rails before publishing an activation target. Hosts without an
activation-capable agent need one manual upgrade to a trusted stable build with
embedded update keys. Keep the existing enrollment, `-state`, server, and
protocol arguments. Run one agent against that state under an OS supervisor
that restarts after a clean exit and starts a fixed executable in a directory
writable by the service account. This is `Restart=always` for systemd,
`KeepAlive` for launchd, or the equivalent setting in a Windows service wrapper
that runs the agent's console command. A manually launched agent exits after
activation and must be started again manually.

Rails fences an eligible agent before delivering the target over authenticated
WSS (v1 or v2). The agent stages and verifies it while existing LB work
settles. After tracked commands and in-flight operations settle, it re-verifies
the bytes it installs, replaces its executable, and exits. Saved
legacy `starting` or `running` metadata can leave an update pending; terminal
executions do not require checking arbitrary descendants. Rails clears the
agent's fence when the restarted agent advertises the target version or newer
over its authenticated socket. The `status` task shows fenced and installed
agents for the current target.

The prior executable is retained alongside the installation as `.previous`
(or `.previous.exe` on Windows). Unix switches the executable path atomically.
Windows renames the running image aside before placing the verified replacement;
if interrupted between renames, the prior `.previous.exe` is still bootable.
If manual recovery is needed, withdraw the bad target first, stop the service,
restore the prior executable to the configured path, then start the service with
the same arguments and state. Withdrawal reopens remaining fences; only use it
once you are ready for work to resume. It does not remove staged files or cancel
a swap already in progress. Publish a higher version for a corrected release.

## Live MCP acceptance

Health checks do not prove authenticated MCP behavior. After MCP schema,
adapter, File, or search changes, use the configured authenticated Later
Bender MCP connector and a fresh tool-surface refresh when required. Verify a
representative `search_memory` call through the connector, including expected
Task/Note/File kinds, compact projects without Rails IDs, plain-text snippets
and highlights, and usable File representation/locator values.

Connector metadata can be stale after deployment. A stale `tools/list` result
is not evidence that the new image is running; correlate the fresh connector
call with the deployed pod image and backend/MCP logs. Do not create production
test data merely to make an acceptance query return a desired kind, and do not
use credentials, signed URLs, or connector tokens in repository artifacts.

## Retired deployment paths

The following are not current production deployment mechanisms and must not be
resurrected because old files or history mention them:

- Kamal and `backend/config/deploy.yml`.
- The old Caddy/public-host routing path.
- Host-global systemd deployment of the MCP adapter in `mcp/deploy/`.

Current production is MicroK8s plus the sibling Helm chart, Traefik ingress,
cert-manager, host PostgreSQL, and the chart-managed private Elasticsearch
and Active Storage volumes.

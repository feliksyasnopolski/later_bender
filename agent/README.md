# Later Bender Remote Agent

This is the minimal native Remote Agent runtime. It implements enrollment,
Ed25519 session authentication, outbound WSS heartbeat/dispatch, native Workspace
preparation/destruction, and native command execution. Native commands run as
the Agent OS user in the prepared Workspace root. Process-group cancellation
and timeout are best-effort; native execution is not a sandbox and daemonized
or escaped descendants are not universally controlled.

Build and run manually:

```sh
go build -o later-bender-agent .
later-bender-agent version
later-bender-agent enroll -server https://later-bender.example -token TOKEN -name "My Mac"
later-bender-agent run -server https://later-bender.example
```

Prebuilt releases are published at
`https://github.com/feliksyasnopolski/later_bender/releases`. Select a version
and download its platform binary, for example:
`https://github.com/feliksyasnopolski/later_bender/releases/download/v0.1.0/later-bender-agent-linux-amd64`.
Releases include `manifest.json` with versioned download URLs, byte sizes, and
SHA-256 digests, plus `checksums.txt`. Older releases are unsigned. The signed
release workflow below adds `manifest.json.sig`. The checksum list is useful
for detecting transfer errors but is not a signature.

The default state directory is the user config directory under
`later-bender-agent`; tests and dogfood can override it with `-state`. The
private key and metadata use mode `0600`, and Workspace state is stored below
`workspaces/WS-N/` with a durable `metadata.json` and `root/` directory.

Enrollment and challenge authentication remain HTTPS. After authentication,
the Agent opens `wss://.../api/remote-agent/stream`. Rails sends provider
operations over that connection and the Agent returns receipts/results over
the same connection. Canonical state and reconciliation remain in Rails and
PostgreSQL; bulk File and Credential paths remain HTTPS.

## Signed releases and staging (LB-135)

### Provision release trust

Provision a dedicated Ed25519 signing key on an offline operator workstation
using your key-management process (OpenSSL 3+ with a private PEM readable by
`openssl pkey` and `openssl pkeyutl`). Keep the private key and its backup
offline. The release key is separate from agents' enrollment keys. Export only
its public half as base64 of the raw 32-byte Ed25519 public key:

```sh
openssl pkey -in "$OFFLINE_KEY" -pubout -outform DER -out public.der
python3 -c 'import base64, pathlib; der = pathlib.Path("public.der").read_bytes(); assert len(der) == 44 and der[:12].hex() == "302a300506032b6570032100"; print(base64.b64encode(der[12:]).decode())'
```

Set the GitHub Actions **repository variable** `AGENT_UPDATE_PUBLIC_KEYS` to
that value. The build embeds it in each Agent binary. A local release build can
use `go build -ldflags "-X main.Version=$TAG -X main.UpdatePublicKeys=$PUBLIC_KEYS" .`
from `agent/`. Without embedded keys or a stable release version, staging is
disabled. Existing agents need a trusted manual bootstrap to a build with the
embedded public key. For planned key rotation, first ship a build embedding
both public keys (comma-separated), signed with the old key. Switch signers
only once agents that must continue updating trust the new key. A compromised
key requires a trusted recovery path; signing with the other key cannot revoke
a key already embedded in an installed binary.

### Prepare and sign one fleet release

1. The existing tag workflow builds Linux amd64/arm64, macOS arm64, and Windows
   amd64 binaries. For a stable `vMAJOR.MINOR.PATCH` tag it gathers the same
   versioned assets into a **draft** GitHub release. The workflow never signs.
2. Transfer the draft binaries and `manifest.json` to the offline workstation.
   Review the tag and source commit and independently verify the binaries against
   a trusted build of that commit using the workflow's build inputs. Checking a
   draft's hashes against its own manifest alone cannot establish provenance.
3. From a trusted checkout, run on the offline workstation:

   ```sh
   python3 agent/sign-release.py "$BUNDLE_DIR" "$TAG" "$FULL_COMMIT_SHA" "$OFFLINE_KEY"
   ```

   The script checks the local bundle against the reviewed tag, commit, versioned
   URLs, sizes and digests, then produces `manifest.json.sig`: the deterministic,
   raw 64-byte Ed25519 signature of the exact `manifest.json` bytes, including
   whitespace. Transfer only the signature back, attach it to the same draft,
   and publish after checking the original binaries and manifest are unchanged.
   Never replace assets on a published tag; issue a higher version for fixes.

### Stage without stopping the agent

Run the installed stable binary as the same OS user that owns the agent state:

```sh
later-bender-agent stage-update -manifest \
  "https://github.com/feliksyasnopolski/later_bender/releases/download/$TAG/manifest.json"
```

Use the same `-state` override as `run`, if applicable. Staging uses a separate
HTTPS client without Agent credentials. It verifies the signature before trusting
the manifest, requires the requested tag to match, and streams only the matching
OS/architecture binary with exact size and SHA-256 checks. A successful stage
keeps the binary, manifest, and signature together under `<state>/updates/<tag>/`.
It does not execute the candidate, replace the installation, change enrollment or
journals, or interact with running commands. Failed downloads are discarded;
the next newer-version attempt clears any scratch bytes left by a process crash
and downloads from the beginning. Concurrent stages for the same state are
serialized by a local OS file lock; contenders fail and can be retried.

Only stable versions strictly newer than both the installed build used to stage
and the highest staged tag are eligible. The version directories record the
staged high-water mark, so keep the highest directory even if the candidate is
rejected for installation. A repeated request for an already staged release is
rejected. Staging has no release discovery or freshness signal: the caller
selects a versioned URL. A future authenticated fleet target must provide that
signal. Staging state is local; restoring an earlier state backup also restores
its staging floor.

### Remaining: unattended activation and rollback

Before either protocol can activate an update, Rails must set a durable,
session-bound drain fence shared by admission and dispatch. For v1 it must
account for starts already handed to the socket, including unacknowledged starts;
for v2 it must cover both offers and spawn grants. Both must keep active work and
its reporting paths alive, exchange active-work status, and confirm quiescence
against the same fenced update attempt. Ambiguous starts and missing reports
must keep activation blocked. A local idle check alone cannot authorize a swap.

After quiescence, a short-lived helper still needs to reverify the selected
candidate, record activation intent, preserve the prior binary and perform a
same-filesystem replacement. It must support the actual launch method (manual
or supervisor-managed on Linux/macOS, and replacement after the old executable
has exited on Windows). Restart with the same arguments and state directory.
Recovery must distinguish a locally broken binary from temporary loss of Rails
or WSS; lack of reconnection alone is not proof of failure. Keep the fence
until a healthy agent reconciles. Partial activation must be resumable or restore
the retained binary. A deliberate manual rollback should use that retained
binary and keep the high-water mark; automatic selection must not loop on a
failed release. These behaviors need runtime acceptance on each supported OS.
Staged files are not an activation procedure.

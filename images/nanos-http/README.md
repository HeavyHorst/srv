# Run a Go HTTP service on Nanos

This example serves `Hello from Nanos!` on `/` and returns `ok` from `/healthz`.
Use an x86_64 Linux build machine with Go, Python 3, and
[NanoVMs OPS 0.1.47](https://github.com/nanovms/ops/tree/0.1.47#installation) on
`PATH`. The builder rejects other OPS versions. The prepared x86_64 host
needs KVM and matching Nanos-aware builds of `srv` and `srv-vm-runner`.
For a prebuilt image, the host does not need OPS. To deploy binaries directly,
set up the builder below.

## Experiment status

This branch runs static Linux amd64 Go binaries on Nanos 0.1.56 and
Firecracker. It includes SSH deploy and rollback, a stable Tailnet node per
app, inherited release configuration, serial logs, and resize while stopped.
Apps can opt into a separate `/data` volume shared across releases. App
backup/restore, export/import, host migration, and RAM snapshots are not
supported.

Do not use `/data` for production data. Deploy, rollback, and restart worked
in a Firecracker test on Btrfs, but repeated tests found acknowledged writes
missing after restart. In a separate Firecracker test on ext4, without `srv`,
10 of 20 runs with concurrent writers lost files or reopened them empty
despite successful file and directory `fsync`. A final global `sync` did not
eliminate the loss. Firecracker accepted `SendCtrlAltDel` but the guest did not
exit within the stop window. Before using `/data` in production, fix or rule
out the suspected TFS metadata-flush race and repeat both tests.

## Deploy a Go binary over SSH

On the `srv` backend, install OPS 0.1.47 on the service's `PATH`
(`/usr/local/bin:/usr/bin:/bin`), and install `build.sh` as a root-owned
executable. The host also needs Python 3 and outbound access to the Nanos
release downloads used by OPS. Go is only needed on the build machine.
Run the example build once and install **only its kernel** in a root-owned,
versioned directory under the runner's `SRV_IMAGES_DIR`. Keep that kernel
in place while any release uses it. No catalog entry or prebuilt app disk
is needed for deploy.

Set these in the `srv` service environment and restart it:

```dotenv
SRV_NANOS_DEPLOY_PORT=80
SRV_NANOS_DEPLOY_KERNEL=/var/lib/srv/images/nanos-http-0.1.56/kernel.img
SRV_NANOS_DEPLOY_BUILDER=/usr/local/bin/srv-nanos-build
SRV_NANOS_DEPLOY_TAGS=tag:nanos-app
```

Use the same `TS_TAILNET` and OAuth credentials (`TS_CLIENT_SECRET`, optionally
`TS_CLIENT_ID`) as for normal guest enrollment. The OAuth client must be allowed
to create auth keys for the listed app tags. These tags apply to the app proxies,
not the SSH backend or the guest VMs. Enable MagicDNS for clients that use the
printed URL.

From the repository root, using a direct SSH connection to that backend:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o ./hello ./images/nanos-http
ssh -T srv deploy hello --port 8080 --health-path /healthz < ./hello
ssh -T srv deploy hello < ./hello-v2
ssh -T srv rollback hello
```

Deploy and rollback require an admin login. The first deploy requires the
guest HTTP port; the health path defaults to `/healthz`. Later deploys reuse
both values from the active release unless overridden. The binary must be a
static Linux amd64 ELF, at most 64 MiB, and listen on the guest interface
(e.g. `0.0.0.0:8080`). Set `--cpus N` and `--ram SIZE` on deploy to override the
host defaults on first deploy or the active VM's settings on later deploys.
A switch needs room for both VMs at once.

Use the app name, not the backing VM name, for lifecycle commands:

```sh
ssh srv app list
ssh srv app inspect hello
ssh srv app stop hello
ssh srv app resize hello --cpus 2 --ram 256MiB
ssh srv app start hello
```

Resize requires a stopped app. Use `--pool NAME` on deploy or resize to join
an existing memory pool, or `--fixed-memory` to leave it. A first deploy into
a pool also requires `--ram`. Rollback restores the previous release but keeps
the current CPU, RAM and pool settings.

### App configuration

Only pass non-secret settings. Environment values are stored in the release
image and app database and may appear in command audit records.

```sh
ssh -T srv app config put hello app.yaml < ./app.yaml
ssh -T srv deploy hello --port 8080 --env LOG_LEVEL=info \
  --env APP_CONFIG=/etc/app/app.yaml < ./hello
ssh srv app config show hello
```

Uploads can precede the first deploy and do not change a running release. Use
plain filenames, with up to 32 files and 256 KiB of file contents per release.
Each deploy inherits the active release's environment and files. New `--env`
values and staged uploads replace entries with the same key or filename. Failed
deploys leave uploads staged for retry. Rollback restores that release's original
environment and files. `app config show` returns the active release's environment
values and the active and staged filenames as JSON, without file contents.

Reinstall `build.sh` on the backend before deploying with configuration. A custom
builder must accept an optional third argument: the srv-generated OPS JSON config.

The command prints the app node's URL, e.g. `http://hello.example.ts.net/`.
Each app has its own Tailnet node and browser origin. The proxy forwards paths
as-is and uses HTTP over the encrypted Tailnet, with no public listener. Use
Tailnet grants for access to the proxy nodes and the configured port; a grant to
a shared tag applies to every node with that tag. For per-app rules, select the
specific node's Tailnet address rather than the shared tag.

`srv` registers the proxy with a one-time OAuth-issued key and reuses the saved
node state after restart. Keep `state/nanos-proxies/` and the app database
together in backups. If an enrolled app loses its local node state, `srv` will
not silently register a replacement. Restore the saved state to recover that
identity. Previously deployed apps from the shared-port prototype get their own
node on startup; the old `/apps/NAME/` URL is no longer served.

The old release serves requests while the new VM boots. Only an HTTP 2xx from
the new release's health path switches the route; redirects and failed probes
leave it alone. `srv` stops the prior release and keeps its disk for rollback.
Rollback boots and checks that release before switching back. An already open
request or upgraded connection can close when its old VM stops. Use deploy and
rollback to manage releases instead of modifying their backing VMs directly.

### Persistent `/data`

Opt in on first deploy:

```sh
ssh -T srv deploy notes --port 8080 --data-size 10GiB < ./notes
ssh -T srv deploy notes < ./notes-v2
ssh srv rollback notes
```

The app owns one writable TFS volume mounted at `/data`. Its size is fixed
at creation (64 MiB through 64 GiB in whole MiB). The release root disk remains
separate. A later deploy or rollback uses the same data disk; rollback does
not undo writes, even writes by a candidate that fails its health check.
Applications must manage the compatibility of their on-disk formats. Treat
this as experimental for durable writes: in Firecracker stop/boot tests,
Nanos 0.1.56 sometimes reopened a file at length zero after the application
had synced it. A normal stop may have to terminate Firecracker. Do not store
the only copy of important data on this volume.

Stateful deploy and rollback briefly interrupt service: `srv` stops the old
writer before booting the candidate. On failure it retains the old route and
retries starting the old release after stopping the failed candidate. An
uncertain runner start fences the volume rather than risking two writers.
Stateless apps still use overlapping releases as described above.

Update both `srv` and `srv-vm-runner`, and reinstall `build.sh`. Custom builders
must accept the generated mount config and, on initialization only, a fourth
argument in bytes; then they must emit a TFS image labeled `srvdata` as
`data.img`. Keep the app volume under `SRV_DATA_DIR/state/nanos-data/APP/data.img`
with the app database and proxy state when taking an offline backup. `srv` does
not auto-create a replacement if an initialized volume goes missing.

## Build and register the image

From the repository root, pass a new output directory:

```sh
./images/nanos-http/build.sh /tmp/nanos-http-0.1.56
```

The script builds with Nanos 0.1.56 and writes `kernel.img` and `rootfs.img`.
Use the script's kernel, not the stock OPS kernel: Firecracker 1.17.0 selects
PVH for the stock kernel, which crashed in the smoke test. The build hides the
PVH entry note in the exported copy so Firecracker uses its Linux boot path.

Copy both files to the host's trusted `SRV_IMAGES_DIR`, and keep the disk on the
same Btrfs filesystem as `SRV_DATA_DIR` so it can be reflinked. Keep the image
directory and files root-owned and readable by the services. For the default
image directory, add this entry to the [image catalog](../../docs/reference/configuration.md#guest-artifacts):

```json
{
  "nanos-http": {
    "kernel": "/var/lib/srv/images/nanos-http-0.1.56/kernel.img",
    "rootfs": "/var/lib/srv/images/nanos-http-0.1.56/rootfs.img",
    "nanos_ready_port": 8080
  }
}
```

Restart `srv` to read the updated catalog. Keep the kernel at its registered
path while any instance still uses it.

## Create, check, and restart

```sh
ssh srv new hello --image nanos-http --guest-network host --cpus 1 --ram 128MiB
ssh srv inspect hello
ssh srv logs hello serial
```

Run `curl` **on the Firecracker host**, using the guest IPv4 address from
`inspect` without the `/30` suffix:

```sh
curl -fsS "http://$GUEST_IP:8080/healthz"
curl -fsS "http://$GUEST_IP:8080/"
```

Expect `ok` and `Hello from Nanos!`, respectively. Then run `ssh srv stop hello`
and confirm the endpoint stops responding. Run `ssh srv start hello` and repeat
the two requests. When finished, remove the instance with `ssh srv delete hello`.

`srv` marks the VM ready after TCP port 8080 accepts a connection; it does not
check the HTTP response or monitor continued health. If the probe times out,
check the serial log and retry `start` to probe the same running guest.

The guest has no SSH or Tailscale identity. It uses ordinary host-mode
networking, which permits host access and outbound NAT; it is not the
`external-only` policy. Nanos uses the address and gateway assigned by `srv`;
the Linux kernel argument and DNS settings are not passed through.

Nanos does not support disk resizing, fsck, kernel upgrades, templates,
backups, export/import, migration, or RAM snapshots. A normal stop may fall
back to terminating Firecracker; do not rely on it to flush application data.

Before rolling back to a `srv` version without Nanos support, retire the
Nanos instances using the current version and remove their entries from the
image catalog. Older `srv` versions ignore the Nanos profile and would try to
start retained instances as Linux guests.

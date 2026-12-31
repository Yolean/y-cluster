# dockerhost: a container daemon in a guest VM

`y-cluster dockerhost` runs dockerd and buildkitd in a guest VM and tells clients how to reach
them, so that builds and Testcontainers suites run unchanged on the host as clients.

| provider | the guest | for |
|---|---|---|
| `qemu` | a KVM guest on a tap device root prepared | Linux machines that must not run a container daemon on the host: hardened hosts, where the daemon would be root-equivalent for the user, and machines where policy says so |
| `applecontainer` | one container on Apple's [container](https://github.com/apple/container) tool, which is a VM of its own | macOS 26 without Docker Desktop; the default on macOS |

The client contract, the lifecycle and the refusals below are the same for both. Where the
providers differ, sections describe the qemu guest and [On macOS](#on-macos-applecontainer) the
other one.

Status: implemented. For qemu the guest, its daemons, TLS, the lifecycle and the idle reaper are
tested on a real KVM guest behind the test harness's loopback forwards (Testing). The product
path, a guest on a tap device that root prepared, has been run with the CLI and the exposure
checks by hand (Exposure checks); `TestDockerhost_Tap` automates both. The remote-only plugin has
run in the qemu guest's definition on Ubuntu with systemd and cloud-init, not yet on KVM. For
applecontainer `TestApplecontainerDockerhost` covers the product path.

## Using it

On macOS nothing has to be prepared or configured. On a KVM host, once per machine, root prepares a
tap device (One-time root setup), and the user who runs the guest names it in
`~/.config/y-cluster/dockerhost.yaml`:

```yaml
network:
  ifname: ycd0                    # tap owned by this user; may be a port of a bridge
  guestAddress: 192.168.123.2/24  # static; clients reach the daemons here
  # gateway: 192.168.123.1        # default: first host address of the subnet
  # dns: [1.1.1.1, 9.9.9.9]       # default; must be reachable through the host's NAT
# memory: 6144                    # MB
# cpus: 4
# diskSize: 60G                   # sparse qcow2: the image store and build caches
# idleTimeout: 8h                 # the guest powers itself off after this long unused; "0" = never
# maxAge: 336h                    # the guest is recreated from the newest image after this (at most 1440h)
```

The network has no default: which device and subnet are the guest's is the host's decision.
The values above are examples.

Then, in any session:

```sh
y-cluster dockerhost provision        # idempotent; cheap when the guest is healthy
eval "$(y-cluster dockerhost env)"
docker run ...; mvn verify ...       # docker and Testcontainers
y-cluster buildctl build ...          # BuildKit, finds the guest without the env
y-cluster dockerhost status           # exits non-zero unless the guest runs and both daemons answer
y-cluster dockerhost teardown         # guest, disk, certificates and state
```

State lives in `~/.cache/y-cluster-dockerhost` (0700); `$Y_CLUSTER_DOCKERHOST_DIR` overrides it,
which y-cluster's tests use. `y-cluster teardown` without `-c` lists the dockerhost with its own
teardown command.

### The daemon is always remote

The guest never emulates a local daemon: no host directory is shared with it, and no published
port is forwarded to the host's 127.0.0.1. Its dockerd refuses the requests that would need
either, because they do not fail by themselves. A bind mount of a client path mounts an empty
directory that dockerd makes in the guest, and a port published on 127.0.0.1 listens where no
client is. The same code would fail on any other remote daemon, a CI environment's included.

| refused, `docker` or API | instead |
|---|---|
| bind mounts of host paths (`-v /path:...`, `--mount type=bind`) | copy files in, or a named volume |
| volumes on a host path (`-o o=bind -o device=/path`) | a plain named volume |
| ports published on a loopback address (`-p 127.0.0.1:8080:80`) | leave out the address, and connect to the host in `DOCKER_HOST` |

```
$ docker run -v $PWD:/src busybox
docker: Error response from daemon: authorization denied by plugin y-cluster-remote-only: y-cluster
dockerhost: bind mount of host path /home/u/repo: the daemon is remote and does not see this machine's
files; copy them into the container or use a named volume
```

Paths that mean the daemon's own machine are allowed: `/var/run/docker.sock` (Testcontainers' Ryuk
mounts it), `/lib/modules`, `/dev`, `/proc` and `/sys` (clusters in containers do). There is no
switch. It is dockerd's authorization plugin (`pkg/dockerhost/remoteonly`) and a guardrail for
portability, not a security boundary: whoever has the client certificate is root in the guest.
y-cluster's own docker provider publishes on 127.0.0.1 by default, so it is refused too.

### Sharing

There is one dockerhost per machine, run by the user who owns its tap device, as host Docker has
always been one daemon. Every session of that user shares the daemon, its images, its containers
and its build cache, and the one client certificate. The certificate is root in the guest for every session of the same uid;
that is accepted with the one-daemon decision. Another user on the machine has no certificate,
and both daemon ports refuse a client without one.

### Secrets

No secrets are baked into images or build contexts; build secrets go through BuildKit's secret
mounts only. y-cluster mounts no host directory into the guest and copies nothing into it but
the files it generates (the guest definition below). Nothing from a credentials directory on the host
is ever mounted or copied into the guest, by y-cluster or by a build: build contexts are what a client sends, and the client
decides what that is.

## End goals

1. `y-cluster dockerhost provision` brings up one guest with dockerd and buildkitd; `teardown`
   removes it. Provision is idempotent: a healthy guest is reused.
2. `y-cluster dockerhost env` prints the environment a client needs, for whatever daemon this
   machine has. Clients do `eval "$(y-cluster dockerhost env)"`. Docker is one of the outputs,
   not the abstraction.
3. A machine with plain Docker (Linux dockerd, Docker Desktop) behaves exactly as today: `env`
   prints nothing, no repo depends on a dockerhost, no test or build gets slower.
4. Builds and tests that already follow the portability rules below need no change to run
   against the guest.

## Decisions

| Decision | Choice | Why |
|---|---|---|
| Instances | At most one dockerhost per machine; no name option | As host Docker has always been: one daemon shared by all sessions. Random mapped ports never collide on one daemon; image and build caches stay warm. |
| Discovery | Environment variables, printed by `dockerhost env` | The only mechanism every client honours. |
| Docker contexts | Not used | Testcontainers Java 2.0.5, Go v0.42.0 and Node 11.13.0 all ignore them and silently use `/var/run/docker.sock`, while the docker CLI follows the context. A context pointing at the guest would split CLI and tests between two daemons. |
| Daemon access | tcp + TLS client certificates | A plain TCP port is open to every local user, and the Docker API is root in the guest. tcp+TLS needs only `DOCKER_HOST DOCKER_TLS_VERIFY DOCKER_CERT_PATH`, which a build tool such as turbo can pass through to tasks. |
| Published ports | Reached at the guest's own address, found through `DOCKER_HOST` | Testcontainers derives `getHost()` from a tcp `DOCKER_HOST`. No 127.0.0.1 assumption, no port forwarding of published ports. |
| Local-only features | Refused, in both providers, without a switch | They fail misleadingly or not at all on a remote daemon, and then in CI. |
| Network, qemu | A tap device root prepared, by name and subnet | y-cluster never creates network devices, never runs as root and never changes the host's firewall. |
| Network, applecontainer | A vmnet network of the guest's own, made by Apple's tool | Needs no root, and gives the guest an address the Mac reaches. |
| buildkitd | Rootful in the guest | Guest root is not host root, as for dockerd; the rootless variant buys nothing inside a disposable guest and depends on the guest kernel's unprivileged user namespaces. |
| Idle reaper | In the guest | Needs no host scheduler: hardened hosts have no systemd user manager for the user (no linger) and no `at`. |
| In-cluster BuildKit | ystack's rootless buildkitd stays as it is | dockerhost is for builds outside a cluster. |
| Testcontainers Cloud, Docker Build Cloud | Out | A new third-party service, outside the EU by default. |

## The environment contract

`y-cluster dockerhost env` prints, when the guest runs:

```
export DOCKER_HOST='tcp://<guest address>:2376'
export DOCKER_TLS_VERIFY='1'
export DOCKER_CERT_PATH='<client dir>'
export BUILDKIT_HOST='tcp://<guest address>:8547'
export BUILDKIT_TLS_DIR='<client dir>'
```

- `DOCKER_CERT_PATH` and `BUILDKIT_TLS_DIR` are the same directory, `~/.cache/y-cluster-dockerhost/client`:
  `ca.pem`, `cert.pem`, `key.pem`, the directory 0700 and the files 0600.
- 2376 is Docker's port for TLS. 8547 is the port of ystack's in-cluster buildkitd.
- `BUILDKIT_TLS_DIR` is read by `y-cluster buildctl`, and by ystack's `y-buildctl` (from the
  version that supports TLS); both pass it as `buildctl --tlsdir`, since buildctl takes TLS
  files only as flags.
- **`y-cluster buildctl`** is BuildKit's buildctl compiled into y-cluster, at the `BuildKitVersion`
  the guest runs (`pkg/dockerhost/versions.go`), so the client never drifts from the server and
  nothing is downloaded. Arguments pass through untouched. Without `--addr` or `BUILDKIT_HOST` it
  dials this machine's guest, and when the guest does not run (after the idle poweroff, say) it
  fails with the provision command instead of buildctl's connection error.
  `scripts/buildctl-refresh.sh` copies only buildctl's own source (`cmd/buildctl`) into
  `pkg/buildctl` after a `BuildKitVersion` bump; the rest of BuildKit is the module at that version.
- **Builds go through BuildKit, not `docker build`.** The docker client y-cluster expects has no
  buildx plugin, and without it `docker build` falls back to the legacy builder, which rejects
  `RUN --mount`. Repos build with `y-cluster buildctl build
  --frontend dockerfile.v0 ...` (or y-build) and adapt where they assumed `docker build`.
- No `TESTCONTAINERS_*` variables are needed. `TESTCONTAINERS_RYUK_DISABLED` stays unset: Ryuk works.
- **Without a running guest, `env` prints nothing** (open question 5, decided). A machine with
  plain Docker, or with a `DOCKER_HOST` someone set on purpose (a CI environment's `tcp://dockerd:2375`, say),
  keeps what it has; `unset` lines would take that away from every shell that runs `env`. The one
  exception: a shell that still carries this dockerhost's own variables (`DOCKER_CERT_PATH` or
  `BUILDKIT_TLS_DIR` is this machine's client directory) gets
  `unset DOCKER_HOST DOCKER_TLS_VERIFY DOCKER_CERT_PATH BUILDKIT_HOST BUILDKIT_TLS_DIR`,
  so after a teardown or an idle poweroff it falls back to the local socket instead of dialing a
  guest that is gone. A guest still in its first boot is not announced.
- `env` never connects to the guest: it reads files and, on macOS, asks `container` whether the
  guest runs. It takes about 50 ms, and is safe in a shell profile.

Rejected forms, with the reason:

| form | problem |
|---|---|
| `DOCKER_HOST=unix://<ssh-forwarded socket>` | Needs `TESTCONTAINERS_HOST_OVERRIDE=<guest address>` and `TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock` (Ryuk otherwise bind-mounts the client-side socket path, which does not exist in the guest, and fails to start in all three languages). Neither is in turbo's passthrough. |
| plain `tcp://...:2375` | Unauthenticated root API on a port every local user can reach. |
| published ports forwarded to the host's 127.0.0.1 | Hides the address problem instead of fixing it; ports from one daemon could collide with host services; needs a forwarder process. |

## The guest

This section is the qemu guest; [On macOS](#on-macos-applecontainer) has the other one. Made by
the qemu provider (`pkg/provision/qemu`, `ProvisionGuest`): the same disk, cloud-init
NoCloud seed (`cloud-localds`), tap attachment and preflight, process handling and teardown as a
cluster node, without k3s and without a kubeconfig context. The guest definition is
`pkg/dockerhost/guest/` and `pkg/dockerhost/guest.go`.

| aspect | built |
|---|---|
| image | Ubuntu 24.04 (noble) cloud image, `noble/current`. Every new guest starts from the newest one: provision fetches `SHA256SUMS` and `SHA256SUMS.gpg`, verifies the signature against Ubuntu's cloud image keys embedded in y-cluster (from the `ubuntu-keyring` package, fingerprints pinned in a test), and downloads the image only into a file named by the signed digest, checking the digest as it writes. Booted with `-machine accel=kvm` as the unprivileged user (group `kvm`). |
| network | A tap device by name, with a static address on its subnet (`network-config` in the seed); the tap may be a port of a bridge that carries the gateway address. The guest reaches the internet through the host's NAT and resolves through public resolvers (default 1.1.1.1 and 9.9.9.9; the host's own resolver is unreachable from the guest by design). |
| dockerd | `docker-ce` 29.8.2 and `containerd.io` 2.3.6 from Docker's apt repository, whose signature apt checks with Docker's key (written by cloud-init, fingerprint `9DC8 5822 9FC7 DD38 854A E2D8 8D81 803C 0EBF CD88` pinned in a test). The packages are held. Rootful in the guest; `-H fd:// -H tcp://0.0.0.0:2376` with `tls`, `tlsverify` and the CA in `daemon.json`. The unix socket stays root's, inside the guest. Logs rotate (json-file, 3 × 20 MB per container). |
| buildkitd | BuildKit v0.33.1 from the GitHub release, unpacked only after its SHA-256 matched the pin. Rootful in the guest, OCI worker (runc), garbage collection on; `tcp://0.0.0.0:8547` with the server certificate and client verification against the same CA. RUN steps use the guest's network namespace (BuildKit's default without CNI). |
| remote-only plugin | `/usr/local/sbin/y-cluster-dockerhost-remote-only`, a systemd unit ordered before dockerd, which does not start without it. y-cluster carries the program for the guest's architecture (`scripts/build-dockerhost-guest.sh`), and it reaches the guest through cloud-init like the other files. |
| BuildKit in dockerd | Serves `docker build`/`buildx` and `docker compose build` with the client's buildx. |
| certificates | Issued by provision for each new guest: a CA, a server certificate with the address clients dial as its only SAN, one client certificate; ECDSA P-256, valid 90 days. **The CA's private key is never written anywhere** -- not to the guest, not to the host; it signs the two certificates in memory and is dropped. Re-issuing means recreating the guest, which issues everything under a new CA. The server key reaches the guest in the NoCloud seed; the seed and the rendered user-data are 0600 in the 0700 state directory and are deleted once the first boot is over. The client key never enters the guest (tested). |
| disk | The guest's own qcow2, backed by the verified image, 60G sparse by default: the image store and the build caches. No host directory is shared. BuildKit garbage-collects its cache; the recreate cycle bounds the rest. |
| kernel limits | `fs.inotify.max_user_instances = 1280` and `max_user_watches = 655360` in `/etc/sysctl.d/90-y-cluster-dockerhost.conf`, the values of GitHub's ubuntu runners: every k3s-in-docker cluster runs a kubelet and a containerd from the guest's one inotify budget, and Ubuntu's 128 instances are below the 256 y-cluster's docker provisioner requires. The first boot applies the file and fails unless the values took effect. A guest made before this gets them when it is replaced. |
| ssh | cloud-init's `ystack` user with a key generated per guest (in the state directory), for provision's checks and a graceful poweroff; `status` prints the command. |
| registry | The guest cannot reach `builds-registry.ystack.svc.cluster.local`; y-build needs `IMPORT_CACHE=false EXPORT_CACHE=false` (skaffold configs already set them). |

Guest-to-host connections are closed here. Testcontainers' own host access (`HostAccessPorts`)
needs none: it dials its sshd sidecar from the test process and tunnels back over that connection.
A suite that has containers connect to a server in the test process directly does not work on a
qemu dockerhost.

### Lifecycle

`provision` holds a lock (`flock` on the state directory's `lock`) for its whole run, so
concurrent sessions wait for one boot instead of starting two. For an existing guest it decides:

| the guest | provision |
|---|---|
| runs and both daemons answer over TLS | reuses it (about 0.3 s) and renews its lease |
| was powered off by its idle reaper | boots it again from its disk (about 25 s, applecontainer 2 s); images and build cache are still there |
| is older than `maxAge` | replaces it with a new one from the newest signed image once nobody uses it; a day past `maxAge` in any case |
| runs daemon versions this y-cluster no longer pins, or an older guest definition (`guestRevision`) | replaces it once nobody uses it |
| was made with another provider, network or size, does not answer, or never finished its first boot | replaces it |

A new guest takes about a minute and a half, on applecontainer 4 s (measured; see Testing).
Replacing a guest discards its images and build cache and issues new certificates under a new CA;
what the new guest needs is downloaded before the old one is removed. A failed provision tears
the half-made guest down and keeps its console log as `last-failure-console.log`.

Health is what a client sees: `GET /_ping` on dockerd and `Control.ListWorkers` on buildkitd
(gRPC over HTTP/2, at least one worker), both over TLS with the client certificate.

The host inventory (`~/.cache/y-cluster-clusters`) records the guest, so `y-cluster teardown`
without `-c` lists it with `y-cluster dockerhost teardown`.

### Idle reaper

The guest powers itself off when nobody uses it: a systemd timer in the guest checks every minute
(from five minutes after boot) and runs `systemctl poweroff` when the guest has been idle for
`idleTimeout` (default 8h), or when it is older than `maxAge` and idle right now. qemu then exits
and frees the memory; the disk stays for the next provision.

- In use means an established TCP connection in the guest's own network namespace other than
  ssh and loopback: a docker or buildctl client, a pull or push under way.
- A client of a published port is not seen, since its connection is translated into the
  container's namespace. A test session keeps the guest through its docker client; an
  application that only uses a database in a container for longer than `idleTimeout` does not.
- Running containers alone do not count, so a forgotten `docker run -d` does not keep the guest
  up forever.
- Every `provision` renews the lease, so a session that provisions before each run keeps
  the guest.
- A service stack left running in containers (a Prometheus, an S3 stand-in) is not use either, so
  it stops with the guest after `idleTimeout`. Raise `idleTimeout` in the configuration for such
  use: the next `provision` applies it with the lease, without recreating the guest.
- The reason goes to the guest's console, which the host keeps in the VM's console log.

## On macOS: applecontainer

Needs macOS 26 on Apple silicon with Apple's container tool, its services running
(`container system start`), and the docker CLI. There is no root step and no required
configuration. `~/.config/y-cluster/dockerhost.yaml` is optional and takes the keys above, except
that `network` has only `guestAddress`:

```yaml
# provider: applecontainer          # the default on macOS
# network:
#   guestAddress: 192.168.123.254/24  # default; the guest's fixed address and with it the subnet
```

Choose another `guestAddress` when the default subnet is taken, the last host address of the
subnet: vmnet hands out addresses from the start of it.

| aspect | built |
|---|---|
| image | Docker's own `docker:29.8.2-dind`, by digest. dockerd and containerd are in it, at the versions the qemu guest has. The kernel is Apple's. |
| guest | One container, `y-cluster-dockerhost`, with every capability and no masked paths: what docker's `--privileged` is, inside a VM of its own. `applecontainer-boot.sh` does on every start what systemd and cloud-init do in the qemu guest, and starts buildkitd and the plugin again when they exit. |
| network | A vmnet network of its own. The container gets another address on every start, so the guest adds a fixed one to its interface, which clients use and the server certificate names. |
| disk | One volume, `diskSize`, sparse: the image store and the build cache. No directory of the Mac is mounted. |
| files | Copied in with `container exec` before the first boot goes on: the same as the qemu guest's, with the server key and never the client's. BuildKit is downloaded on the Mac and checked against its digest. |
| amd64 images | Run under Rosetta. |
| memory | The VM takes memory as it needs it, up to `memory`, and returns none until it stops. The idle reaper stops it; `container stop y-cluster-dockerhost` does it now, and the next `provision` starts it. |
| logs | `container logs y-cluster-dockerhost`: dockerd, buildkitd and the plugin. |

### What the guest reaches

There is no firewall outside the guest that y-cluster could rely on, so the guest filters its own
egress (`applecontainer-egress.sh`), for containers, builds and itself:

- the internet: open;
- the Mac: its DNS, and TCP ports 49152-65535, where macOS puts a server that listens on port 0.
  A test that starts a server and has a container connect to it works, and the Mac's ordinary
  services are out of reach;
- everything else in 10/8, 172.16/12, 192.168/16, 100.64/10 and 169.254/16, the LAN and other
  containers and clusters on the Mac included: refused, with a TCP reset.

It is a guardrail: a privileged container is root in the guest and can remove it. A hostile image
is not what it is for.

### Coming from Docker Desktop

- Quitting Docker Desktop is enough. Uninstalling it takes its docker CLI and its credential helper
  along: `docker` is usually a link into `/Applications/Docker.app`. Install the CLI another way
  first, and replace `"credsStore": "desktop"` in `~/.docker/config.json`, or pulls fail.
- Run `eval "$(y-cluster dockerhost env)"`; no docker context is used (Decisions).
- `docker.client.strategy` in `~/.testcontainers.properties` can pin Testcontainers for Java to a
  local socket; remove that line.
- macOS may ask whether the app that runs the client, a terminal or an IDE, may find devices on
  local networks. It needs Allow (System Settings > Privacy & Security > Local Network): the
  guest's address is one.

## Patching

This is the qemu guest. The applecontainer guest has no package updates of its own: the image and
BuildKit are pinned, change with y-cluster releases, and `maxAge` recreates the guest and its
certificates.

- **The guest is recreated on a cycle**, from the newest signed cloud image: `maxAge`, default 14
  days, at most 60, enforced by provision (as soon as the guest is idle, and a day later in any
  case) and by the guest's idle reaper (it powers an over-age guest off when idle, and the next
  provision recreates it).
- **dockerd, containerd and buildkitd are pinned** in `pkg/dockerhost/versions.go` and change only
  through y-cluster releases. The packages are held in the guest, so unattended-upgrades never
  moves them; a guest whose versions a newer y-cluster no longer pins is replaced at its next idle
  provision.
- **Inside the guest, unattended-upgrades stays on** (the cloud image's default: daily, Ubuntu's
  security origins), for the Ubuntu packages around the pinned ones. It does not reboot the guest;
  a new kernel arrives with the recreate cycle.
- **Advisories for the pinned versions** are followed by the y-cluster maintainers for Docker
  Engine (moby), containerd and BuildKit (their GitHub security advisories and release notes),
  with a y-cluster release that bumps the pins as the response. Ubuntu's own advisories are
  covered by unattended-upgrades in the guest and by the recreate cycle.

## Logging

The guest's journal is not shipped by y-cluster. A site that ships logs from its hosts decides
whether the guest is covered; the guest is a development guest with no customer data, recreated
at least every 14 days by default. The guest keeps its own journal (persistent, until the guest
is recreated); the host keeps the guest's console log next to its disk until teardown.

## Exposure checks

To run before first use on a machine, and the results kept. `TestDockerhost_Tap` (Testing) runs
them on the prepared tap and logs each result:

- `ss -tulpn` on the host before and after provision: no new listener on `0.0.0.0` or `[::]`, and
  qemu on a tap listens on nothing;
- from a container in the guest: the host at its tap address and at its public address, the
  private ranges (10/8, 172.16/12, 192.168/16, 100.64/10) and the metadata address
  169.254.169.254 are unreachable, while the internet is reachable (the control that makes the
  refusals mean something); a published port is reachable from the host at the guest's address;
- both TLS ports refuse a client without a certificate, a certificate from another CA, and plain
  HTTP.

Other guests on the host are not probed: the private ranges check covers their subnet, and a
check that reached them would touch them.

The same TLS and refusal checks, and the loopback-only host listeners, pass in the test harness
(Testing).

## One-time root setup

y-cluster never does this: it consumes the tap by name, never runs as root and never changes
the host's firewall or sysctls. A human runs it once per machine, on a hardened host from
outside the host's own sessions, since the hardening of a host is not changed from inside it.

The guest network must keep:

- no forward from the public interface to the dockerhost guest (no DNAT, no published ports);
- the guest denied private ranges and the metadata address on egress;
- no reach from the dockerhost guest to other guests, or from them to it;
- no new connections from the guest to the host (replies only), so the host's own services,
  its resolver included, are not reachable from the guest. The host connects to the guest.

### With systemd-networkd and nftables

Example for a tap `ycd0`, gateway `192.168.123.1/24`, guest `192.168.123.2`, with `<user>` the
account that runs the guest.

`/etc/systemd/network/61-ycd0.netdev` (any name)

```ini
[NetDev]
Name=ycd0
Kind=tap

[Tap]
User=<user>
Group=<group>
```

`/etc/systemd/network/61-ycd0.network`

```ini
[Match]
Name=ycd0

[Network]
Address=192.168.123.1/24
ConfigureWithoutCarrier=yes
LinkLocalAddressing=no
IPv6AcceptRA=no

[Link]
RequiredForOnline=no
```

On a host that already has an nftables table for guest NAT, add these lines to its existing
chains rather than a table of their own: when the forward chain has policy drop and drops every
forwarded packet it does not name, a second table could accept nothing.

```
  chain postrouting {   # add
    ip saddr 192.168.123.0/24 oifname "<public-if>" masquerade
  }
  chain forward {       # add, after the established/invalid rules
    iifname "ycd0" oifname "<public-if>" ip saddr 192.168.123.2 ip daddr != { 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10, 169.254.0.0/16 } accept
  }
  chain input {         # add
    iifname "ycd0" ct state established,related accept
    iifname "ycd0" drop
  }
```

then `networkctl reload` and reload the firewall. No DNAT rule: nothing from the public
interface reaches the dockerhost. The forward chain's policy drop keeps guests on different taps
apart in both directions. IPv4 forwarding must be on. If the ruleset is managed by a
configuration tool, make the change there, or the tool overwrites a hand edit.

### On another Linux machine

`scripts/qemu-tap-host-setup.sh ycd0 10.89.0.1/24` creates a transient tap owned by the
invoking user (`sudo`), with the gateway address and IPv4 forwarding; for persistence use the
systemd-networkd files above. Without a firewall that already has a forward policy, an own table
gives the same guarantees:

```
table inet ycluster_dockerhost {
  chain postrouting {
    type nat hook postrouting priority srcnat; policy accept;
    ip saddr 10.89.0.2 oifname "<uplink>" masquerade
  }
  chain forward {
    type filter hook forward priority filter; policy accept;
    oifname "ycd0" ct state established,related accept
    oifname "ycd0" drop
    iifname "ycd0" ip saddr != 10.89.0.2 drop
    iifname "ycd0" ip daddr { 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10, 169.254.0.0/16 } drop
  }
  chain input {
    type filter hook input priority filter; policy accept;
    iifname "ycd0" ct state established,related accept
    iifname "ycd0" drop
  }
}
```

### On a bridge

A host that keeps its guests on a bridge gives the dockerhost a tap that is a port of the bridge
(`ip tuntap add dev ycd0 mode tap user <user>; ip link set ycd0 master <bridge> up`, or
`Bridge=` in the tap's `.network`). The configuration names the tap; provision accepts the
gateway address on the bridge.

## Portability rules for consumers

Hold for host Docker, a CI environment's `tcp://dockerd:2375`, and the dockerhost alike.

A dockerhost enforces rule 2, and rule 1 for published ports (The daemon is always remote).

1. Address containers with `getHost()`/`Host(ctx)` and the mapped port. Never `localhost`/`127.0.0.1`.
2. No bind mounts of host paths. Copy files in (`withCopyFileToContainer`, `Files:`) or use named
   volumes and `exec`. A lint rule against `withBindMounts` helps keep this.
3. Prefer random host ports. A fixed port must be advertised with the daemon's host, not
   localhost, and collides with any concurrent run on the same daemon (and with a run less than
   ~10 s earlier, before Ryuk reaps).
4. No `host.docker.internal`; use Testcontainers host access. Containers that connect to a server in
   the test process by address work where the daemon's network allows it: on applecontainer when
   the server listens on port 0, not on a qemu dockerhost.
5. testcontainers-go host access needs the fix in testcontainers/testcontainers-go#3877 (merged
   2026-09-04, not in v0.44.0), so a consumer pins a testcontainers-go version that has it.

## Consumer status

On applecontainer, a downstream repository's whole integration test suite, eight packages in Go
and Node with k3s in containers among them, passes against the guest with its default size.

Before the KVM guest existed:

A downstream repository's integration tests were run against a stand-in remote daemon (see
below). Which of them work follows the rules above:

| kind of test | remote daemon | notes |
|---|---|---|
| Testcontainers suites that follow the rules above, Java, Go and Node | work | timings within a few percent of the host daemon |
| image builds with `contain --tarball` + `docker load` | work unchanged | |
| y-build (BuildKit over TLS) | works with a y-build that supports TLS | cold build 173 s over TLS vs 178 s plaintext |
| docker buildx: OCI to client, `--load`, `docker-image://` contexts, `docker save` | work | same timings as host |
| a service advertising `localhost:<port>` (a Kafka broker, say) | fails | rule 3 |
| a k3s container with a kubeconfig for `127.0.0.1:6443` and a fixed port | fails | rules 1, 3 |
| `docker port` plus 127.0.0.1 | fails | rule 1 |
| tests with data bind mounts | fail | rule 2 |
| Quarkus Dev Services tests | not run | fixed localhost ports |
| k3d / y-cluster docker provider based tests | out of scope | they provision clusters on localhost ports; the qemu provider covers KVM hosts |

The stand-in was a docker-in-docker daemon on host Docker with TLS on a bridge address, and
BuildKit v0.33.0 with TLS. The consumers have not yet run against the KVM guest.

## Open questions

1. Consumer suites against the guest: not yet run.
2. Guest memory: qemu's resident memory was 1.9 GB after the first boot with a 4 GB guest, the
   same after a container run and a build, and 1.0 GB after a restart (Testing). The proof of
   concept measured 1.2 GB idle and 2.9 GB after tests.
3. Exposure checks on a real guest: pass by hand (Exposure checks); `TestDockerhost_Tap` runs
   them on a prepared tap.
4. `env` without a guest: decided -- nothing, except `unset` lines for a shell that still carries
   this dockerhost's own variables.
5. buildkitd rootful or rootless in the guest: decided -- rootful.

## Testing

```sh
scripts/build-dockerhost-guest.sh                                       # first: what y-cluster embeds
go test ./pkg/dockerhost/... ./pkg/provision/qemu/ ./cmd/y-cluster/     # unit tests; no VM
# applecontainer, on a Mac; leaves a dockerhost in use alone
go test -tags e2e,applecontainer -run TestApplecontainerDockerhost ./e2e/
# a real guest; docker and buildctl clients on PATH or named by the variables
Y_CLUSTER_E2E_DOCKER=... Y_CLUSTER_E2E_BUILDCTL=... \
  go test -tags 'e2e kvm' -run TestDockerhost_TestForwards -timeout 60m ./e2e/
# the product path and the exposure checks, on a prepared tap
Y_CLUSTER_E2E_DOCKERHOST_IFNAME=ycd0 Y_CLUSTER_E2E_DOCKERHOST_GUEST_ADDRESS=192.168.123.2/24 ... \
  go test -tags 'e2e kvm' -run TestDockerhost_Tap -timeout 40m ./e2e/
```

`TestDockerhost_TestForwards` is a test harness, not a way to use the dockerhost: the guest is on
qemu user-mode networking with dockerd, buildkitd and ssh forwarded to 127.0.0.1, so published
container ports have no address the host reaches. It is not reachable from the CLI or the
configuration file. It covers the first boot, the TLS contract and the refusals, a `docker run`
and a `buildctl build`, the guest definition (pins held, unattended-upgrades on, no shared
directories, no CA key and no client key in the guest), idempotent provision, the idle reaper
powering the guest off, `env` after that, the restart from the disk with its image cache, and
teardown.

`TestApplecontainerDockerhost` covers the same on applecontainer, on the product path, with a
published port, builds for both architectures and what containers reach. `test.sh` runs it when
the container services run.

Measured on a development host (4 GB / 2 vCPU guest, image already downloaded): a new guest
in 1m23s, of which the first boot (apt install of the pinned packages, the BuildKit download,
both daemons up) took 52 s; a reused guest in 0.27 s; a restart after the idle reaper in 23 s; a
cold `docker run busybox` 2 s and a cold `buildctl build` 2 s.

Measured on a MacBook with an M5 Pro, downloads done: a new applecontainer guest in 4 s, a reused
one in 0.2 s, a restart in 1.6 s.

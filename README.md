# tiny-cloud

[![ci](https://github.com/Diptyajeet/tiny-cloud/actions/workflows/ci.yml/badge.svg)](https://github.com/Diptyajeet/tiny-cloud/actions/workflows/ci.yml)

A small self-hosted cloud platform in Go. `git push` an app, and it is built, run in an isolated container, given a URL and kept healthy.

The container runtime, image puller, scheduler, reconciler and load balancer are written from scratch. No Docker, containerd, runc or Kubernetes is used to run apps.

> **This is a learning project. It is not safe for running untrusted code.** [Why, and what is protected](docs/SECURITY.md)

![Push an app, crash it, watch it recover, deploy a bad version, see it rejected](docs/demo.gif)

*Recorded in GitHub Actions by [`scripts/demo.sh`](scripts/demo.sh). Pauses longer than 2 seconds are shortened.*

## What it does

- **Deploys by `git push`.** Detects Go, Node.js, Python and static sites, or reads `tcloud.yaml`.
- **Replaces versions without losing requests**, and keeps the old one if the new one fails.
- **Restarts** crashed apps and **moves** them off dead machines.
- **Rolls back**, scales by hand or by load, stores secrets encrypted, keeps volumes.
- **Survives itself:** apps keep running while the control plane restarts.

## How it works

```mermaid
flowchart LR
    Dev["git push / tcloud CLI"] -->|token| CP["Control plane<br/>API, scheduler, reconciler"]
    CP <-->|mutual TLS| A1["Agent"] --> R1["Containers"]
    CP -->|routes| P["Reverse proxy"]
    User["Visitors"] -->|HTTP, HTTPS| P --> R1
```

| Read | About |
|---|---|
| [ARCHITECTURE](docs/ARCHITECTURE.md) | everything between `git push` and a live URL |
| [RUNTIME](docs/RUNTIME.md) | how a container is made from kernel features |
| [NETWORKING](docs/NETWORKING.md) | bridge, firewall, proxy, HTTPS |
| [SCHEDULER](docs/SCHEDULER.md) | placement, reconciliation, the simulator |
| [DEPLOYS](docs/DEPLOYS.md) | rolling updates, health checks, rollback |
| [SECURITY](docs/SECURITY.md) | protections and known gaps |
| [DECISIONS](docs/DECISIONS.md) | what was chosen, and what was rejected |
| [STUDY GUIDE](docs/STUDY_GUIDE.md) | reading order, 25 interview questions |

## Quick start

You need a Linux machine with systemd, cgroup v2, `git` and `nftables`, for example Ubuntu 24.04. A virtual machine is the best choice. The installer lists its changes and asks first; everything listens on localhost only.

```sh
curl -fsSLO https://github.com/Diptyajeet/tiny-cloud/releases/download/v0.1.0/tcloud_v0.1.0_linux_amd64.tar.gz
curl -fsSLO https://github.com/Diptyajeet/tiny-cloud/releases/download/v0.1.0/checksums.txt
sha256sum --check --ignore-missing checksums.txt
tar -xzf tcloud_v0.1.0_linux_amd64.tar.gz
sudo ./tcloud_v0.1.0_linux_amd64/install.sh
sudo cat /var/lib/tcloud/admin.token | tcloud login http://127.0.0.1:7070
```

On ARM, replace `amd64` with `arm64`. Then, in a git repository with your app:

```sh
tcloud init                # writes tcloud.yaml, adds the git remote
git add . && git commit -m "First version"
tcloud deploy              # or: git push tcloud main
```

The app is at `http://<name>.localhost:8080`. [`examples/`](examples) has one app per language.

```sh
tcloud status              # replicas, health, last crash
tcloud logs --follow
tcloud scale 3
tcloud rollback
printf 'top secret' | tcloud secrets set GREETING
tcloud backup backup.tar
tcloud help                # everything else
```

Remove everything, including data:

```sh
sudo ./tcloud_v0.1.0_linux_amd64/uninstall.sh --purge
```

## Configuration

`tcloud.yaml`; only `name` is required if the language is detected.

```yaml
name: my-app
build: npm ci
run: npm start
port: 3000
replicas: 2
memory: 256MB
cpu: 0.5
health: /health
autoscale: {min: 2, max: 6, cpu: 70}
```

`volumes: [{name: data, path: /data}]` keeps files across deploys. Such an app has one replica and stays on its machine.

## Tests

| What | How |
|---|---|
| Decisions of the control plane | 2,000 simulated histories with crashes, lost and repeated messages; [planted bugs](scripts/mutation-check.py) must be found |
| Isolation, limits, cleanup | privileged tests on x86 and ARM: break-out attempts, memory hog, fork bomb, 100 cycles without a leak |
| The whole platform | three agents, real `git push`, continuous requests during deploys, killed machines and control planes |
| Races, hostile input | race detector on unit and end-to-end tests; fuzzing of config, manifests and archives |
| Installation | a fresh machine is compared before installing and after uninstalling |

```sh
go test ./...                                # any system
scripts/dev-test.sh ./internal/runtime       # privileged, in a disposable Docker container
```

## Benchmarks

| What | Samples | p50 | p99 | slowest |
|---|---|---|---|---|
| Start a container | 300 | 17.07ms | 186.48ms | 293.79ms |
| Kill and remove a container | 300 | 21.67ms | 126.72ms | 132.49ms |
| Deploy without a build step, 2 replicas | 10 | 7.54864s | too few samples | 7.74928s |
| GET /health directly from the container | 5000 | 100µs | 180µs | 35.03ms |
| GET /health through the proxy | 5000 | 280µs | 550µs | 1.01ms |

Hardware: INTEL(R) XEON(R) PLATINUM 8573C, 4 threads, 16 GB memory, Linux 7.0.0-1020-azure, go1.27.5.

One run on a shared GitHub Actions machine, measured by [`scripts/bench.sh`](scripts/bench.sh); expect other numbers elsewhere. A deploy starts two replicas one after the other, and each has to stay healthy for 2 seconds.

## Limitations

- **Isolation** has [known gaps](docs/SECURITY.md#known-gaps): a shared uid range, no disk limits, a seccomp deny list, and apps can reach each other.
- **One control plane.** While it is down, apps run but crashed ones are not replaced.
- **Traffic to other machines** passes through their agent and breaks when it restarts.
- **A crash loses the requests** that the crashed replica was handling.
- **Volumes** are plain directories on one machine, not in backups, and stay after an app is deleted. During a deploy, two versions use them together for a moment.
- **No Dockerfiles**, private registries, zstd layers, or databases as a service.
- **HTTPS for real domains** (ACME) was only tested against a local test server.
- **Docker on the same machine** can block the containers' internet access; `tcloud doctor` explains the fix.
- Secrets an app prints in changed form, such as Base64, are not recognised in its logs.

## License

[MIT](LICENSE)

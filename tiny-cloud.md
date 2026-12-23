# tiny-cloud: autonomous build brief

Build a small self-hosted cloud platform in Go, from an empty repo to a tested release. The user runs `git push`; the platform builds the app, runs it in an isolated container, gives it a URL and keeps it healthy. The owner is asleep while you work. Read this whole file before starting.

- Repo: `github.com/Diptyajeet/tiny-cloud` (also the Go module path)
- Branch: `main`
- Binary: `tcloud`

## 1. How to work

**First action:** if there is no `CLAUDE.md` in the repo root, create one containing only `@tiny-cloud.md`, so this brief is loaded in every session.

**Don't ask questions.** Make a sensible decision, record it in `docs/DECISIONS.md` (what, why, alternatives), and continue. Don't stop after a phase to report. Work until section 9 is met.

**Keep state on disk.** Maintain `PROGRESS.md` with a checklist of phases, the current task, known bugs and the next step. Update it before every commit. At the start of a session, or after context is compacted, read this file, `PROGRESS.md` and `git log --oneline -20`, then resume. Never restart finished work.

**When stuck:** find the root cause first. After three failed approaches to the same problem, choose a simpler correct design, or move the feature to "Known limitations" and continue. Never do this for the guarantees in section 4. If one can't be made to hold, say so at the top of the README and in `PROGRESS.md`.

**If something external blocks you** (login, permission, network, root password), don't work around it. Log the exact manual step under "Needs owner" in `PROGRESS.md` and continue with everything else.

### Authorized by the owner
- Create, edit and delete files inside this repo
- Install Go modules this project needs
- Run this project's own tests as root inside disposable GitHub Actions runners, or in a local privileged Docker container created for this project and removed afterwards
- Commit and push to `main` of this repo
- Add GitHub Actions workflows that test and publish `v0.1.0` as a GitHub Release

### Not allowed
- Running the runtime or its tests as root directly on the owner's machine
- Changing the owner's firewall, network, systemd, Docker settings or system files
- Mounting the owner's home directory, or anything outside this repo, into a privileged container
- Removing containers, images or volumes this project didn't create
- Touching other repos, force-pushing, or rewriting pushed history
- Renting servers, buying domains, spending money or creating accounts
- Exposing any service to the public internet
- Committing secrets, or adding credentials beyond the built-in `GITHUB_TOKEN`

### Commits
- Small, working commits with clear messages, pushed at least once per phase.
- **Never add Claude as an author, co-author or contributor.** No `Co-Authored-By` trailer, "Generated with" line or session link in commits, tags, PRs or release notes. Use the owner's existing git identity and don't change git config.

### Honesty
- Never delete, skip or weaken a test to make it pass. A test that needs root may skip locally, but must run in CI.
- Never fake demo output or invent benchmark numbers.
- State clearly that this is a learning project and is **not safe for running untrusted code**.

## 2. Environment

The runtime needs Linux with cgroup v2. Detect the OS, kernel, cgroup version, Docker access and Go version first, and record them in `PROGRESS.md`.

| Work | Where it runs |
|---|---|
| CLI, API, scheduler, proxy logic, unit tests | Any OS |
| Runtime and integration tests | GitHub Actions Ubuntu runner with `sudo` |
| Faster local runtime tests, if Docker works | Disposable privileged container |

- Keep Linux-only code behind build tags. The CLI must build on Linux, macOS and Windows.
- Overlayfs usually can't be stacked on a Docker container's own overlay filesystem. Put the test data directory on a tmpfs or a dedicated Docker volume.
- If Docker isn't available, use GitHub Actions for every privileged test.

## 3. Architecture

```
git push / tcloud CLI
        |
Control plane: API, git receiver, state store, scheduler, reconciler
        |                                   |
   mutual TLS                         Reverse proxy <- HTTP(S) users
        |                                   |
Agent on each machine: builds, runs and health-checks containers
        |
Runtime: namespaces, cgroups, overlayfs, OCI images
```

```
cmd/tcloud/            one binary: server, agent and CLI
internal/runtime/      namespaces, cgroups, mounts, process lifecycle
internal/image/        registry client, layer store, unpacking
internal/network/      bridge, veth pairs, addresses, firewall rules
internal/build/        app detection and builds
internal/store/        durable control-plane state
internal/scheduler/    pure placement logic
internal/reconcile/    desired state versus actual state
internal/agent/        node agent
internal/proxy/        routing, load balancing, TLS
internal/api/          HTTP API and authentication
internal/secrets/      encryption
internal/sim/          simulated cluster for scheduler and reconciler tests
examples/              sample apps
docs/
```

Use the current stable Go release. **Write the runtime, image puller, scheduler, reconciler and proxy logic yourself.** Don't call Docker, containerd, runc or Kubernetes to run apps. Allowed dependencies: `golang.org/x/*`, a netlink library, an embedded key-value store such as bbolt, a YAML parser, and the Prometheus client.

One control plane manages many agents. A highly available control plane is out of scope for v0.1. Running apps and the last known proxy routes must keep working while the control plane process restarts.

## 4. Guarantees

These matter more than features.

1. A failed build or failed health check never replaces a working release.
2. A normal deploy of a healthy app with two or more replicas drops no requests.
3. An accepted deploy survives a control-plane crash, and either completes or fails cleanly after restart.
4. The reconciler is idempotent: running it repeatedly on a correct system changes nothing.
5. Memory, CPU and process limits are enforced by the kernel.
6. Stopping an app leaves no stray processes, mounts, cgroups, network interfaces or firewall rules.
7. Secrets are encrypted at rest and never appear in logs, API responses, build output or process arguments.
8. The scheduler never assigns more memory than a machine has available.

### Security baseline
- Use user, PID, mount, network, UTS, IPC and cgroup namespaces. Container root maps to an unprivileged host user.
- Use `pivot_root`, private mount propagation, a minimal `/dev`, masked sensitive `/proc` paths, dropped capabilities, `no_new_privs` and a seccomp filter.
- Run a small init as PID 1 that reaps zombies and forwards signals.
- Place a process in its cgroup **before** the app starts.
- Verify the digest of every image manifest and layer.
- Unpack archives safely. Reject path traversal and links that escape the root, and test this with malicious archives.
- Never build shell commands from user input.
- Bind to localhost by default. Require a token for every API call, and mutual TLS between agents and the control plane.
- Agents join using a single-use token that expires.

## 5. App configuration

Each app may include a `tcloud.yaml`:

```yaml
name: my-app
build: npm ci
run: npm start
port: 3000
replicas: 2
memory: 256MB
cpu: 0.5
health: /health
volumes:
  - name: data
    path: /data
```

If it's missing, detect Go, Node.js, Python and static sites, and print what was chosen. `tcloud init` writes the file. Full Dockerfile support is out of scope.

## 6. Phases

Work in order. A phase is done only when its tests pass, `go vet ./...` is clean, and the work is pushed.

### Phase 0: Setup
- Confirm push access with a first small commit. If it fails, log it and keep committing locally.
- Go module, layout, `Makefile`, MIT license, `.gitignore`, CI with normal and privileged test jobs
- **Done when** CI is green and the privileged job has created and removed a namespace and a cgroup.

### Phase 1: Container runtime
- Lifecycle: create, start, signal, stop with timeout, kill, delete, inspect
- Namespaces, root filesystem, resource limits, logs, exit codes and out-of-memory detection
- Recovery of running containers after the agent restarts
- **Done when** tests prove process, filesystem and hostname isolation, a memory hog is killed, a fork bomb is contained, and 100 start/stop cycles leak nothing.

### Phase 2: Images and networking
- Pull public OCI and Docker images with token authentication, multi-architecture selection and digest checks
- Shared layer storage, overlayfs, whiteout files and garbage collection
- Bridge network, address allocation, DNS and outbound access. Firewall rules live in the project's own table
- **Done when** an Alpine-based container runs, reaches another container and the internet, and cleans up fully.

### Phase 3: Builds and git push
- Git receiver over authenticated HTTP. Each app gets its own repo
- Build inside a resource-limited container with a timeout, a cache and live logs
- Every successful build becomes an immutable, numbered release
- **Done when** sample Go, Node.js, Python and static apps deploy with a real `git push`, and a broken build leaves the old release running.

### Phase 4: Control plane, scheduler and reconciler
- Durable state with schema versions; agent registration and heartbeats
- Scheduler: filter machines by resources, then score by free capacity and spreading replicas
- Reconciler: compare desired and actual state, act, and retry with capped backoff and jitter
- Simulator with a virtual clock and seeded randomness: machines crash, messages are delayed, dropped or repeated, and the control plane restarts
- A failing seed must print the exact command to replay it
- **Done when** 2,000 seeds converge to the desired state without breaking a guarantee, and one CI test runs three agents.

### Phase 5: Proxy and releases
- Host-based routing, load balancing, WebSockets, timeouts, connection draining and request size limits
- Startup, readiness and liveness checks
- Rolling deploys, automatic rollback and manual rollback
- HTTPS through a local certificate authority for development and ACME for real domains. Test ACME only against a local test server
- **Done when** a continuous load test records zero failed requests during a deploy and a rollback.

### Phase 6: Operations
- Encrypted secrets passed as environment variables, with the master key stored separately from the data and readable only by its owner
- Persistent volumes. An app with a volume stays on its machine and is never moved automatically, because its data can't follow
- Autoscaling on CPU or request rate, with limits and a cooldown
- Log rotation, live log streaming, Prometheus metrics, and control-plane backup and restore
- **Done when** apps without volumes move off a dead agent, scaling reacts to load, and a restored backup recovers every app definition and secret.

### Phase 7: CLI and install
- `init`, `login`, `apps`, `deploy`, `logs --follow`, `status`, `scale`, `rollback`, `secrets`, `nodes`, `doctor`
- Useful errors that say what failed and what to do next; `--json` output for scripts
- `tcloud doctor` checks kernel, cgroups, ports and permissions without changing anything
- Install and uninstall scripts that show their changes and ask before making them, plus systemd units
- **Done when** a fresh Ubuntu CI runner can install it, deploy an app, visit it, roll back and uninstall with nothing left behind.

### Phase 8: Release and demo
- Record a real terminal session in CI: push an app, open it, crash it, watch it recover, deploy a bad version, see it rejected. Put the recording in the README
- Benchmark container start time, deploy time and proxy latency on named hardware
- When CI is green, tag `v0.1.0`. Publish the full binary for Linux (amd64 and arm64), CLI-only binaries for macOS and Windows, and checksums
- **Done when** the downloaded release has been checked, or the blocker is logged.

## 7. Testing and documentation

- CI runs formatting, vet, unit tests, `go test -race ./...`, privileged integration tests and a short simulation on every push.
- Fuzz the config parser, image manifest parser and archive unpacker for 60 seconds each.
- No sleeps to hide timing problems. Use the virtual clock, or poll with a deadline.
- Every privileged test cleans up after itself, even when it fails.

Write docs for a student who must explain this project in an interview:

- `README.md`: what it is, demo, architecture diagram, quick start, limitations, benchmarks
- `docs/ARCHITECTURE.md`: everything that happens between `git push` and a live URL
- `docs/RUNTIME.md`, `docs/NETWORKING.md`, `docs/SCHEDULER.md`, `docs/DEPLOYS.md`
- `docs/SECURITY.md`: protections, known gaps and why untrusted code is unsafe
- `docs/STUDY_GUIDE.md`: code reading order, 25 interview questions with answers pointing to real files, a comparison with Docker and Kubernetes, and 5 features the owner can add personally, from easy to hard
- `docs/DECISIONS.md`

Every command in the README must have been run and shown to work.

## 8. If time or usage is short

Cut in this order: autoscaling, ACME, Python detection, benchmarks, arm64 builds, WebSockets. Never cut isolation, cleanup, digest checks, safe unpacking, rollback, simulation tests or honest documentation. A smaller platform that works beats a larger broken one.

## 9. Finished means

- [ ] Every phase meets its "Done when" line, or the gap is listed in the README
- [ ] CI is green on the latest `main` commit, including privileged tests
- [ ] The release is live and checked, or listed under "Needs owner"
- [ ] No containers or volumes created by this project remain on the owner's machine
- [ ] No Claude attribution in any commit, tag or release
- [ ] `PROGRESS.md` ends with a **Morning report**: what works, links, test and seed counts, known bugs, and anything the owner must do

Before finishing, review the full codebase once as a critical reviewer, looking for container escapes, leaked secrets, resource leaks, races and misleading claims. Fix what you find, then write the Morning report.

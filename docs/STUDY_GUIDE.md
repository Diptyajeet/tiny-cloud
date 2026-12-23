# Study guide

For understanding this project well enough to explain it, change it and defend it.

## Reading order

| # | Read | Look for |
|---|---|---|
| 1 | [ARCHITECTURE.md](ARCHITECTURE.md) | the eleven steps from push to URL |
| 2 | `internal/scheduler/scheduler.go` | a decision as a pure function |
| 3 | `internal/store/state.go` | everything the platform remembers |
| 4 | `internal/reconcile/reconcile.go`: `Step`, then `converge` | desired versus actual state |
| 5 | `internal/sim/sim.go`: `Run`, then `checkAlways` | how the above is tested |
| 6 | `internal/runtime/shim_linux.go`: `runShim`, `startInit` | how a container is born |
| 7 | `internal/runtime/init_linux.go`: `setupRoot`, `runExec` | what isolates it |
| 8 | `internal/network/network_linux.go` | bridge, veth, firewall |
| 9 | `internal/image/unpack.go` | handling hostile input |
| 10 | `internal/agent/agent_linux.go`: `apply`, `recover` | surviving a restart |
| 11 | `internal/proxy/proxy.go`: `pick`, `RoundTrip` | balancing and safe retries |
| 12 | `internal/api/git.go`: `receive`, `HookMain` | a push from the inside |

Then break something on purpose: remove a line, predict which test fails, and run it.

## 25 interview questions

**1. What is a container?**
A normal process that the kernel shows a restricted view (namespaces), gives limited resources (cgroups) and denies certain rights (capabilities, seccomp). There is no "container" object in the kernel. → `internal/runtime/shim_linux.go`, `startInit`

**2. How is it different from a virtual machine?**
A virtual machine has its own kernel on virtual hardware. Containers share the host's kernel, so they start in milliseconds, but one kernel bug is enough to escape. → `docs/SECURITY.md`

**3. Why `pivot_root` and not `chroot`?**
`chroot` only changes where path lookups start, and a privileged process can climb out. `pivot_root` replaces the root mount, and the old one is then detached: the host's files no longer exist in that namespace. → `init_linux.go`, `setupRoot`

**4. What does the user namespace buy you?**
Root inside (uid 0) is uid 100000 outside. A process that escapes has no rights over the host's files. → `startInit`, `UidMappings`

**5. Why does a container need an init process?**
PID 1 inherits orphans and must reap them, and it ignores signals it has no handler for. Without init, `SIGTERM` might do nothing and zombies pile up. → `runInit`

**6. Why must a process be in its cgroup before it starts?**
Otherwise it could allocate memory or fork before the limits apply. `clone3` can create it inside the cgroup, so there is no gap. → `startInit`, `UseCgroupFD`

**7. What happens when an app uses too much memory?**
The kernel kills the whole cgroup (`memory.oom.group`). The shim reads `memory.events` and reports it, and the user sees "used more than its 64 MB of memory". → `cgroup_linux.go`, `oomKilled`

**8. How do image layers work?**
Each layer is a directory. Overlayfs stacks them read-only and puts a writable directory on top. A deleted file is recorded as a whiteout. Containers share the layers and only pay for what they change. → `mountOverlay`, `internal/image/store.go`

**9. How can unpacking a tar file be dangerous?**
Entries named `../../etc/passwd`, or a symlink to `/etc` followed by a file "below" it, write outside the target. Here the names are checked and every operation goes through `os.Root`, which cannot leave. → `internal/image/unpack.go`

**10. Why check digests if the download uses HTTPS?**
HTTPS proves who sent the data, not that it is the right data. The digest names the exact content, so a broken or hacked registry or mirror is noticed. → `internal/image/registry.go`

**11. How does a container reach the internet?**
Through a veth pair to a bridge, which is its gateway. The host forwards the packet and replaces the source address (masquerade). → `internal/network/network_linux.go`

**12. Tell me about a hard bug.**
After a restart, apps were sometimes unreachable for 30 seconds. The host's neighbour table still paired the reused IP address with the old container's hardware address. `ip neigh` showed it. Hardware addresses are now derived from IP addresses, so the cached entry stays right. → `hardwareAddr`

**A second one:** one in a hundred containers took 5 seconds to stop. The kernel stack of the waiting process (`/proc/<pid>/stack`) showed `sync_inodes_sb`: unmounting an overlay flushes the entire disk. The mount option `volatile` skips that. → `mountOverlay`

**13. What is a reconciler, and why not just run commands?**
It compares desired and actual state and acts on the difference, again and again. A command that gets lost is lost; a difference is still there at the next look. → `reconcile.go`, `Step`

**14. What is the difference between level-triggered and edge-triggered?**
Edge-triggered reacts to the change ("it crashed"), level-triggered to the state ("one is missing"). The second survives missed events. → `converge`

**15. How do you handle lost, repeated or late messages?**
Messages contain the full state, so losses and repeats do not matter. Version numbers let the agent ignore a late one. → `Reply`, and `apply` in `internal/agent/agent_linux.go`

**16. What if the control plane crashes during a deploy?**
The deploy was saved before it was confirmed. After a restart the reconciler reads it and goes on. Apps keep running, because agents and proxy do not need the control plane for that. → `Server.update`, `TestControlPlaneCrash`

**17. How do you make sure no machine is overcommitted?**
Memory is reserved at assignment and released only when the agent has confirmed that the container is gone, not when it was told to stop. → `observe`, `place`

**18. How do you deploy without losing requests?**
Start new, wait until healthy, take old off the routes, wait for the proxy's confirmation, wait for running requests, then stop. → `drain`, `updateRoutes`, `docs/DEPLOYS.md`

**19. When may a proxy retry a request?**
When it is certain that the app has not seen it. Here: only if no connection could be opened. A repeated POST could charge someone twice. → `balancer.RoundTrip`

**20. How do you test a distributed system?**
Decisions are kept free of I/O, then run with virtual time and simulated faults. One seed reproduces one exact history, so a failure can be replayed. → `internal/sim`

**21. How do you know the tests are any good?**
Plant bugs and see whether they are found. → `scripts/mutation-check.py`

**22. How does a new machine join securely?**
With a token that works once and contains the fingerprint of the cluster's certificate authority. The token proves the agent to the server, the fingerprint proves the server to the agent. After that both use mutual TLS. → `internal/agent/link_linux.go`, `join`

**23. How are secrets protected?**
Encrypted at rest with a key stored elsewhere, bound to their app and name, passed through pipes, never in arguments, logs or API answers. They are in the app's environment, so the app itself can still leak them. → `internal/secrets`, `docs/SECURITY.md`

**24. What is the CAP trade-off here?**
There is one control plane, so its state is always consistent, but while it is down nothing new can start. Running apps are not affected. High availability would need a consensus protocol such as Raft. → `docs/ARCHITECTURE.md`

**25. What would you do differently for production?**
A virtual machine or gVisor around each app, a uid range per app, disk quotas, network policies, a replicated control plane, users with roles, and an outside audit. → `docs/SECURITY.md`, "Known gaps"

Answer these with your own experience, too: read the code until you could have written the answer.

## Compared with Docker and Kubernetes

| Topic | tiny-cloud | Docker | Kubernetes |
|---|---|---|---|
| Runs containers with | own runtime | containerd and runc | containerd or CRI-O, and runc |
| Parent of a container | shim | containerd-shim | the same |
| Images | pulls, gzip layers only | pulls, builds, pushes | through the runtime |
| Building | detects the language, runs one command | Dockerfile, BuildKit | not included |
| Unit | replica with one container | container | pod with one or more |
| Network | one bridge per machine, tunnel to others | bridge, overlay with Swarm | one flat network, by plugins |
| Desired state | one reconciler | restart policies only | many controllers around one API |
| State | bbolt, one server | local files | etcd, replicated |
| Scheduling | filter and score, two resources | none | filter and score, many plugins |
| Agent learns its work | asks twice a second | does not apply | watches the API |
| Traffic | built-in proxy | published ports | Services and Ingress |
| Seccomp | deny list | allow list | the runtime's, if enabled |
| Volumes | directory on one machine | local, plugins | storage drivers that can move |

The ideas are the same: shim, layers, reconciliation, filter and score, readiness, rolling updates. What is missing is breadth, plugins, high availability and years of hardening.

## Five features to add yourself

From easy to hard. Each says where to start.

1. **`tcloud apps --sort memory`.** Sort the list by memory in use. The data is already in `App.Instances`. Start in `cmd/tcloud/client.go`, `cmdApps`. *Learn: the CLI and the API types.*
2. **Zstandard layers.** Some images use them. Go has no zstd in its standard library, so decide about a dependency. Start where the gzip reader is created in `internal/image`. *Learn: media types and streaming.*
3. **A disk limit per container.** Measure the `upper` directory regularly and stop containers that use too much, then read about project quotas for doing it properly. Start in `watch`, `internal/agent/worker_linux.go`. *Learn: why polling a limit is weaker than enforcing it.*
4. **Isolate apps from each other.** Put a bridge port isolation flag or nftables rules between apps. Start in `ruleset`, `internal/network/network_linux.go`, and write the attack test first. *Learn: nftables and testing security.*
5. **A uid range per app.** Then an escaped process could not touch other apps. Layers are shared, so they need idmapped mounts (`mount_setattr`). Start with `IDBase` in `internal/runtime/spec.go` and find everything that uses it. *Learn: user namespaces in depth.*

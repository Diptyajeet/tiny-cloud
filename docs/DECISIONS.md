# Decisions

Each entry says what was chosen, why, and what was rejected.

## 1. A shim process per container
**What:** `tcloud __shim` is the parent of each container, not the agent.
**Why:** the agent can restart or be upgraded while containers, their logs and exit codes survive.
**Rejected:** agent as parent (its death would orphan containers and lose exit codes).

## 2. Mounts live in the shim's own mount namespace
**What:** overlayfs is mounted after the shim has entered a private mount namespace.
**Why:** the host's mount table never contains a container mount, so a crash cannot leak one. The kernel drops the mount with the last process.
**Rejected:** mounting on the host and unmounting later, which needs crash recovery code.

## 3. One shared uid range
**What:** container uid 0 is host uid 100000 for every container, and layers are stored with shifted owners.
**Why:** layers can be shared without copying or idmapped mounts.
**Cost:** a process that escaped would have the same host uid as other containers. Listed in `SECURITY.md`.

## 4. No `/sys` in containers
**Why:** web apps do not need it and it exposes much of the kernel.

## 5. Seccomp deny list
**What:** dangerous calls are refused; everything else is allowed.
**Why:** short enough to read and explain. An allow list is stronger but breaks apps in subtle ways when incomplete.

## 6. Firewall through the `nft` program
**What:** the project's rules are fed to `nft -f -` on standard input as one transaction.
**Why:** it avoids a second netlink dependency, and the script can be read. Names in it are validated against a strict pattern.
**Rejected:** `iptables`, which shares tables with other programs.

## 7. `os.Root` for unpacking
**What:** all file operations of the archive unpacker go through Go's `os.Root`, with explicit checks in front.
**Why:** two independent layers. The checks give clear errors; `os.Root` stops what they might miss, including symlink races.
**Note:** absolute symlinks are kept, because images use them and they only have meaning inside the container.

## 8. gzip layers only
**Why:** zstd would need another dependency. The error message says so.

## 9. The reconciler is a state machine without I/O
**What:** time, reports and randomness are arguments; the caller persists the state before it sends anything.
**Why:** the simulator runs the production code, and one seed replays one exact history.
**Check:** `scripts/mutation-check.py` plants bugs and expects the simulator to find them.

## 10. Agents pull a complete list
**What:** an agent sends everything it runs and receives everything it should run, with a version number.
**Why:** lost, late and repeated messages are harmless. The next exchange repairs everything.
**Rejected:** commands such as "start X", which would need exactly-once delivery.

## 11. Memory is charged until proven free
**What:** a stopped or unreachable container still counts against its machine until the agent has confirmed that it is gone.
**Why:** otherwise a slow stop would let the scheduler overcommit the machine.

## 12. Apps with a volume have one replica
**What:** they are pinned to the machine that holds the data. During a deploy, old and new version share the volume for a few seconds.
**Why:** the alternative, stopping the old version first, would let a bad release replace a working one.
**Cost:** apps that lock their data directory cannot do a rolling deploy.

## 13. Standard library for HTTP plumbing in the proxy
**What:** `httputil.ReverseProxy` copies headers and handles protocol upgrades. Choosing a replica, retrying, counting, draining and limits are written here.
**Why:** the plumbing is standardised and easy to get subtly wrong; the interesting logic is the rest.

## 14. The proxy is a separate process
**What:** it gets its routes through a unix socket and keeps them on disk.
**Why:** apps stay reachable while the control plane restarts, and the part that faces visitors cannot read the database or the master key.

## 15. Traffic to other machines goes through their agent
**What:** the proxy opens a mutual TLS connection to the agent, which passes it on to the container.
**Why:** no overlay network such as VXLAN, and traffic between machines is encrypted.
**Cost:** requests to a machine break while its agent restarts. On the proxy's own machine `--direct` avoids this.

## 16. The git program receives pushes
**What:** `git receive-pack --stateless-rpc` behind our own authenticated HTTP handler, and a fixed `post-receive` hook.
**Why:** the pack protocol is large and security-sensitive, and git is its reference implementation.

## 17. Builds do not get secrets
**Why:** build output is stored, shipped and logged. A secret in it could not be taken back.
**Cost:** private package registries are not supported.

## 18. Secrets do not belong to releases
**What:** a rollback runs with the current secrets.
**Why:** a rollback must not revive a password that was replaced because it leaked.

## 19. Deleting an app keeps its volumes
**Why:** data cannot be rebuilt. Removing the directory by hand is a deliberate act.

## 20. The control plane restarts crashed containers, not the agent
**Why:** one place decides, so backoff, health and placement cannot contradict each other.
**Cost:** nothing is replaced while the control plane is down.

## 21. Hardware addresses follow from IP addresses
**What:** containers and the bridge get fixed addresses instead of random ones.
**Why:** neighbours cache the pair. With random ones, a reused IP address was unreachable for up to 30 seconds.

## 22. Containers need a binary without cgo
**What:** releases are built with `CGO_ENABLED=0`; `--shim` names another binary for tests with the race detector.
**Why:** the same file runs as PID 1 inside the container, where the host's C library does not exist, and Go cannot change the rights of all threads in a cgo program.

## 23. An app without a build command reserves nothing for its build
**Why:** the agent only repacks files. Reserving 1 GB blocked deploys on small machines.

## 24. A waiting deploy says why
**What:** `Waiting` and `Problem` are part of the state and shown to the pusher.
**Why:** "no machine has 1GB memory free" can be fixed; silence cannot.

## 25. The installer refuses to repair
**What:** `install.sh` stops if anything of an earlier installation exists.
**Why:** guessing what an unknown state means is how installers destroy data.

## 26. Tools used only for tests
**What:** Pebble (ACME server), asciinema and agg (recording). None is part of the product or its dependencies.

## 27. Container file systems are mounted `volatile`
**What:** the kernel does not flush a container's writable layer to disk.
**Why:** unmounting would otherwise flush the whole host file system, and a container's end would wait for the writes of all others. The benchmark showed 5 seconds.
**Cost:** none for us: the writable layer is never used again. Volumes are not affected.

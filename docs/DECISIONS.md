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

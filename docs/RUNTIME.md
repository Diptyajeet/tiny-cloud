# The container runtime

A container is not a kernel object. It is a normal process with restricted views (namespaces), restricted resources (cgroups) and restricted rights (capabilities, seccomp). `internal/runtime` assembles those pieces; `internal/image` supplies the files.

## Three processes per container

```
agent
 └─ tcloud __shim        waits for the container, writes logs and exit code
     └─ tcloud __init    PID 1 inside: forwards signals, reaps zombies
         └─ the app
```

- **Shim** (`shim_linux.go`). If the agent were the parent, its restart would lose the exit code and the log pipe. The shim is small and survives the agent.
- **Init** (`InitMain` in `init_linux.go`). The kernel treats PID 1 specially: signals without a handler are ignored, and orphans become its children. Most apps are not written for that.

## Starting a container

1. `Runtime.Create` writes the spec to disk. `Runtime.Start` starts the shim in a new mount namespace and sends it the spec, including secrets, through a pipe. Nothing secret appears in arguments or files.
2. The shim mounts the image layers with overlayfs. The mount exists only in the shim's namespace, so it disappears with the last process, even after a crash. The option `volatile` matters: without it, every unmount flushes the whole disk, and stopping a container once took 5 seconds.
3. It creates the cgroup and writes the limits: `memory.max`, `memory.swap.max=0`, `memory.oom.group=1`, `cpu.max` and `pids.max`.
4. It clones init with new user, PID, mount, network, UTS and IPC namespaces **directly into that cgroup** (`UseCgroupFD`, clone3). There is no moment at which it runs without limits.
5. Init waits on a pipe. Meanwhile the shim moves one end of a veth pair into the new network namespace.
6. Init enters a cgroup namespace, sets the host name and builds the root filesystem (`setupRoot`): a new `/proc`, a minimal `/dev`, volumes, masked kernel files, then `pivot_root`. The host's files are now not just hidden but absent from the mount namespace.
7. Init starts the exec stage, then drops its own rights before it lets that stage continue.
8. The exec stage (`ExecMain`) looks up the user in the image, drops capabilities, sets `no_new_privs`, loads the seccomp filter and calls `execve`.
9. A status pipe that closes on `execve` tells the shim, and then the agent, that the app has really started. An error arrives as text through the same pipe.

## Why each protection is there

| Protection | Stops |
|---|---|
| User namespace: uid 0 inside is uid 100000 outside | root in the container being root on the host |
| PID namespace | seeing or signalling other processes |
| `pivot_root`, private propagation | reaching the host's files, and mounts leaking out |
| Mount targets resolved with `openat2(RESOLVE_IN_ROOT)` | an image whose `/etc` is a symlink to the host's |
| Masked `/proc` paths, no `/sys` | reading kernel memory layout, changing kernel settings |
| Capabilities, `no_new_privs` | gaining rights through setuid programs |
| Seccomp filter | mount, ptrace, bpf, io_uring, keyrings, new user namespaces and unusual socket families |
| Init made undumpable | the app reading PID 1's memory, which holds its environment |

See [SECURITY.md](SECURITY.md) for what is still missing.

## Stopping

`Stop` sends SIGTERM through init and waits. Then it writes to `cgroup.kill`, which ends every process of the group at once; even a fork bomb cannot outrun it. The shim removes the cgroup and the network interface. `Delete` repeats all of it, so it also cleans up after a shim that was killed.

Processes are identified by PID **and** start time, and signals go through a pidfd. A reused PID can never be hit by accident.

## Images

- `registry.go` talks to registries, including the anonymous token dance of Docker Hub.
- A tag resolves to a manifest list, then to the manifest for this architecture, then to layers. Every step is checked against its SHA-256 digest **while** it is downloaded (`NewVerifier`). The unpacked layer is checked against the digest in the image configuration too.
- `unpack.go` extracts through `os.Root`, which cannot leave its directory, and rejects absolute paths, `..`, links that climb out and archives that grow too large.
- Layers are stored once, by digest, and shared read-only by all containers. Deleted files are recorded as whiteouts, in the form overlayfs expects.
- `Store.GC` removes layers no container or recent image needs.

## Try it

`scripts/dev-test.sh -v ./internal/runtime` runs the privileged tests in a disposable Docker container. `internal/runtime/testdata/probe` is the program inside; its `attack` mode tries everything in the table above and must be refused every time.

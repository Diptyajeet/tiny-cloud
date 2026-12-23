# Architecture

One binary, `tcloud`, plays every role. Four of them are long-running processes.

| Process | Runs as | Job | State it keeps |
|---|---|---|---|
| `tcloud server` | normal user | API, git receiver, scheduler, reconciler | `state.db` (bbolt), git repositories, artifacts, build logs |
| `tcloud proxy` | normal user | sends visitors to containers | `routes.json`, the last routes it was given |
| `tcloud agent` | root, on each machine | builds, runs and health-checks containers | images, layers, volumes, containers |
| `tcloud __shim` | root, one per container | parent of one container | that container's logs and exit code |

Each of these can be killed without stopping the apps, except the shim: a container ends with its shim, on purpose, so nothing can run unsupervised.

```mermaid
flowchart TB
    Dev["git push / tcloud CLI"] -->|token| API
    Visitor -->|HTTP, HTTPS| Proxy
    subgraph control["Control plane machine"]
        API["API and git receiver"] --> Rec["Reconciler and scheduler"]
        Rec <--> DB[("state.db")]
        Rec -->|routes, unix socket| Proxy["Reverse proxy"]
    end
    subgraph machine["Every machine"]
        Agent --> Shim --> App["init and app in namespaces"]
    end
    Agent <-->|"sync twice a second, mutual TLS"| Rec
    Proxy -->|direct, or tunnel through the agent| App
```

## From `git push` to a live URL

Follow it in the code; every step names the function.

1. **Push.** Git sends the commit to `POST /git/<app>.git/git-receive-pack` over HTTP. `Server.receive` (`internal/api/git.go`) has already checked the token. The first push of an unknown name creates the app. The request body goes to the real `git receive-pack`, which stores the objects in the app's own bare repository.
2. **Hook.** Git runs the repository's `post-receive` hook, which is `tcloud __hook` (`HookMain`). It asks the control plane, through a unix socket and with a token valid for this push only, to deploy the commit.
3. **Detection.** `build.Detect` (`internal/build/detect.go`) reads `tcloud.yaml`, `go.mod`, `package.json`, `requirements.txt` or `index.html` straight from the commit and decides which images and commands to use. The choice is printed to the pusher.
4. **Acceptance.** `Controller.Push` creates a deploy, and `Server.update` writes it to disk before anything is answered. From here a crash of the control plane cannot lose it.
5. **Build.** `Controller.advanceDeploy` places a build on a machine through `scheduler.Place`. On its next sync the agent learns about it, fetches the source as a tar stream and runs the build command in a container (`agent.build`, `internal/agent/build_linux.go`). Output is sent back every 200 ms and streamed to the pusher as `remote: …`.
6. **Artifact.** The result is packed into a gzip tar and stored on the control plane under its SHA-256 digest. The build's image reference is pinned by digest too. Both together become an immutable, numbered release.
7. **Rollout.** `Controller.converge` starts one replica of the new release. The agent pulls the image, adds the artifact as the top overlay layer, and starts the container (`agent.startReplica`).
8. **Readiness.** The agent requests the health path until it answers. It reports the replica as healthy, and the control plane waits until it has stayed healthy for 2 seconds.
9. **Routes.** `Controller.updateRoutes` puts the new replica into the route table and takes an old one out. The proxy confirms the new table.
10. **Drain.** Only after that confirmation, and once the old replica's last request has finished, is it told to stop. Steps 7 to 10 repeat until every replica is new.
11. **Live.** The pusher sees `Release 2 is live` once no request can reach the old release any more.

## How the parts talk

**Agent to control plane.** An agent sends the complete list of what it runs and gets the complete list of what it should run. There are no commands such as "start X". A lost or repeated message changes nothing, because the next exchange says the same again. Each answer carries a version. An agent ignores an answer older than one it has acted on, so a delayed message cannot bring a stopped container back.

**Control plane to proxy.** The same idea: the whole route table five times a second, with a generation number. The proxy's answer says which generation is in use and how many requests are in flight.

**Proxy to container.** On the same machine the proxy connects directly (`--direct`). For other machines it opens a mutual TLS connection to the agent, which passes the bytes on (`wire.DialTunnel`, `wire.ServeTunnel`).

## Identity

- The control plane owns a private certificate authority. Its key is stored encrypted.
- `tcloud nodes token` creates a join token that works once and expires after an hour. It contains the fingerprint of the authority, so the joining agent can recognise the right server before it trusts anything.
- An agent creates its own key and receives a certificate for the name it joined with. The control plane also remembers the key, so a removed machine is refused although its certificate has not expired.
- Certificates carry a role. An agent accepts tunnels only from the proxy and log requests only from the server.
- Users authenticate with a random token. Only its hash is stored.

## What happens when something dies

| What | Effect | Recovery |
|---|---|---|
| App process | its replica leaves the routes | a new one starts, with growing pauses if it keeps crashing |
| Shim | the kernel kills its container | like a crash |
| Agent | its containers keep running; in tunnel mode their traffic is interrupted | the new agent finds them on disk and continues |
| Machine | after 15 s it counts as dead | apps without volumes start elsewhere |
| Control plane | apps and routes keep working, nothing new starts | it reads `state.db` and continues every deploy |
| Proxy | apps are unreachable while it is down | it starts with the last routes from its own disk |

## Backup

`tcloud backup` streams a consistent snapshot of the database, then repositories and artifacts. The master key is left out on purpose. Volumes are not included. `tcloud restore` refuses a non-empty directory and checks that the master key can decrypt every secret. It then moves all counters far ahead, because agents have already seen higher versions than the backup knows.

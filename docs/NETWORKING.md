# Networking

## Inside one machine

```
           internet
              │  masquerade
   ┌──────────┴──────────┐
   │ host     tcloud0    │  bridge, 10.88.0.1/20
   └───┬──────────┬──────┘
     veth       veth          one pair per container
       │          │
   eth0 .0.2   eth0 .0.3      in the containers' own namespaces
```

`network.Setup` creates the bridge and the firewall table; it can run any number of times. `network.Attach` creates a veth pair, which is a virtual cable, and puts one end into the container.

**Addresses.** The agent picks the lowest free address (`Node.Allocate`). What is in use is read from the containers on disk, so no separate list can go stale. An address is reused only after its container has been removed.

**Hardware addresses** are derived from the IP address. A machine remembers which hardware address belongs to an IP address (`ip neigh`). With random ones, a reused address was unreachable until that memory expired, up to 30 seconds. This was a real bug here; the test for it is in `internal/itest`.

**DNS.** The container gets the machine's resolvers. Loopback resolvers such as systemd-resolved's are replaced by the real ones behind them, because 127.0.0.53 means something else inside the container.

## Firewall

All rules live in one nftables table named after the bridge, replaced in a single transaction. Removing the table removes every trace. The rules:

- Traffic leaving the bridge gets the machine's address (masquerade).
- Containers cannot open connections to the host itself. Answers and ping are allowed.
- Containers cannot reach 169.254.0.0/16, where clouds publish machine credentials.

Containers can reach each other and the local network. That is a limitation, not a feature.

Docker sets the policy of its own FORWARD chain to DROP, and a packet has to pass every table. If Docker runs on the same machine, containers may have no internet access; `tcloud doctor` detects this and says what to do.

## The proxy

`internal/proxy` is one HTTP server for all apps.

- **Routing:** the first label of the host name is the app: `my-app.localhost`.
- **Balancing:** the replica with the fewest requests in flight wins, in rotation among equals (`Proxy.pick`).
- **Retries:** only if no connection could be opened. Then nothing has been sent, so repeating is safe even for a POST. After that the app may have acted on the request, and the visitor gets an error instead.
- **Draining:** the proxy counts requests per replica. A replica that has left the table keeps its running requests.
- **WebSockets** and streamed answers pass through unchanged.
- **Limits:** 100 MB per body, 64 KB of headers, 10 seconds to send them, 60 seconds until the app starts to answer.
- **Restart:** the last table is on disk, so the proxy serves without the control plane.

The HTTP details (hop-by-hop headers, protocol upgrades) come from Go's `httputil.ReverseProxy`. Choosing a replica, retrying, counting and draining are this project's code.

## HTTPS

- **Development:** the proxy creates a certificate authority restricted to the platform's domain and signs certificates on demand. Import `/var/lib/tcloud/proxy/local-ca.crt` to visit without a warning.
- **Real domains:** `--acme-url <directory>` gets certificates through ACME, only for hosts that belong to an app. This has been tested against Pebble, a local test server, and **never** against a public authority.

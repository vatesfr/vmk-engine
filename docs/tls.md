# TLS

vmk-engine can serve its API over HTTPS. This page covers the server side, the
certificate lifecycle, and how clients (XO in particular) must be configured.
**TLS only protects the API if the client verifies the server certificate.** A
client with `insecure: true`, or any other way of skipping that check, gives the
API key to whoever sits on the network path: read
[Never disable certificate verification](#never-disable-certificate-verification)
before configuring a client.

## What TLS protects

Without TLS, anything on the network path between the client and vmk-engine can
read and modify requests: routers, firewalls, proxies, the hypervisor's virtual
switch, the CNI overlay between nodes. The API key travels in the `API-Key`
header. It is static, so whoever captures it once can use it until it is changed.

With TLS and a client that verifies the certificate:

- the requests, the headers (the API key included) and the responses are encrypted;
- any modification, replay or reordering of the traffic breaks the connection;
- a machine on the path cannot impersonate vmk-engine: it does not hold the
  private key matching a certificate the client trusts.

TLS does not protect against:

- a compromised endpoint: the node running vmk-engine, the XO VM, or a
  hypervisor that can read their memory;
- traffic analysis: IPs, ports, server name (SNI), sizes and timing stay visible;
- denial of service: a machine on the path can still drop or reset connections.

## Server setup

TLS is on by default. The binary refuses to start without a certificate unless
`--no-tls` is given, and the chart sets `tls.enabled: true`. See
[Debugging without TLS](#debugging-without-tls) to turn it off.

### With cert-manager (default)

cert-manager is already installed on a Cluster API management cluster
(`clusterctl init` installs it). The chart creates its own issuers and does not
reuse those of the CAPI providers, which `clusterctl upgrade` manages.

```bash
helm upgrade --install vmk-engine ./charts/vmk-engine \
  --namespace vmk-system \
  --set config.namespace=capi-system \
  --set apiKey.existingSecret=vmk-engine-api-key \
  --set 'tls.ipAddresses={10.0.0.50}'   # names or IPs clients use, see below
```

The chart creates four cert-manager objects:

```
Issuer <release>-selfsigned ─> Certificate <release>-ca   (CA, 10 years)
                                 └─> Issuer <release>-ca ─> Certificate <release>-tls (90 days)
```

| Object | Role |
| --- | --- |
| `<release>-selfsigned` Issuer | Signs the CA certificate itself; used once |
| `<release>-ca` Certificate | The CA clients trust. Its key is never mounted in a pod |
| `<release>-ca` Issuer | Signs the server certificate with the CA key |
| `<release>-tls` Certificate | The certificate vmk-engine serves, mounted in the pod |

Clients trust the long-lived CA, not the server certificate, so the server
certificate can be renewed (with a new key each time) without touching any client.

### With an existing Secret

Set `tls.existingSecret` to a `kubernetes.io/tls` Secret in the release
namespace. No cert-manager object is created; renewal is yours.

```bash
kubectl -n vmk-system create secret tls vmk-engine-tls --cert=tls.crt --key=tls.key
helm upgrade --install vmk-engine ./charts/vmk-engine \
  --namespace vmk-system \
  --set config.namespace=capi-system \
  --set apiKey.existingSecret=vmk-engine-api-key \
  --set tls.existingSecret=vmk-engine-tls
```

To create a CA and a server certificate by hand, on a trusted machine (not a
cluster node):

```bash
umask 077

# CA, once. Keep ca.key offline or in a vault: it can sign certificates clients accept.
openssl req -x509 -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -keyout ca.key -out ca.crt -days 3650 -subj "/CN=vmk-engine CA" \
  -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
  -addext "keyUsage=critical,keyCertSign,cRLSign"

# Server key and signing request.
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -keyout tls.key -out tls.csr -subj "/CN=vmk-engine"

# Every name and IP clients use must be listed here.
cat > tls.ext <<'EOF'
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=serverAuth
subjectAltName=DNS:vmk-engine,DNS:vmk-engine.vmk-system.svc,DNS:vmk-engine.vmk-system.svc.cluster.local,IP:10.0.0.50
EOF

openssl x509 -req -in tls.csr -CA ca.crt -CAkey ca.key -CAcreateserial \
  -out tls.crt -days 90 -sha256 -extfile tls.ext

openssl verify -CAfile ca.crt tls.crt
```

Renewing means repeating the last two commands, and the key and request ones if
the key changes, then updating the Secret. vmk-engine picks up the new files on
its own.

### Without Helm

```bash
http_server --tls-cert-file=/path/tls.crt --tls-key-file=/path/tls.key
```

Both flags are required, unless `--no-tls` is given. The certificate is loaded at
startup, so a missing or invalid file stops the server at once.

### Debugging without TLS

`--no-tls` serves plain HTTP. The server logs a warning and refuses the flag
together with a certificate flag. With Helm, `tls.enabled=false` passes it, the
Service goes back to port 80 and the install notes print a warning. `make
run-local` and the local manifest `k8s/deployment.yaml` use it.

Keep it to `127.0.0.1` or to a proxy that terminates TLS in front of the
Service. To inspect a server running with TLS, there is no need to turn it off:

```bash
kubectl -n vmk-system port-forward svc/vmk-engine 8443:443
curl -k -H "API-Key: $VMK_ENGINE_API_KEY" https://127.0.0.1:8443/kubernetes/clusters
```

`-k` skips the certificate check. It is acceptable here only: the port-forward
tunnel to the Kubernetes API is encrypted and ends on your machine. The server
never listens in HTTP and HTTPS at once, so that no forgotten plain HTTP port
bypasses TLS.

## Certificate names

The client checks that the name or IP it connects to is in the certificate's
Subject Alternative Names. With cert-manager the chart always includes the
Service's in-cluster names:

```
<release>
<release>.<namespace>
<release>.<namespace>.svc
<release>.<namespace>.svc.cluster.local
```

Add what clients outside the cluster use with `tls.dnsNames` and
`tls.ipAddresses`, for example the node IPs of a `NodePort` Service. A client
connecting through a name or IP missing from this list fails with a hostname
mismatch: add the name, never disable verification.

## Lifecycle

### Server certificate renewal

With cert-manager the server certificate lasts 90 days and is renewed 30 days
before it expires (`tls.certManager.duration`, `tls.certManager.renewBefore`).
Kubernetes updates the mounted Secret in the pod within about a minute, and
vmk-engine reloads the files without a restart: new connections get the new
certificate, open ones (SSE streams) keep the old one until they reconnect.

The Secret is mounted as a directory; never mount it with `subPath`, which
freezes the file and stops renewals from reaching the pod.

The 30-day margin leaves time to notice a cert-manager failure:

```bash
kubectl -n vmk-system get certificate
kubectl -n vmk-system describe certificate <release>-tls
```

### CA rotation

The CA lasts 10 years. Rotate it before it expires, or at once if its key may
have leaked. Clients must trust the old and the new CA during the switch:

1. Save the current CA: `kubectl -n vmk-system get secret <release>-ca -o jsonpath='{.data.ca\.crt}' | base64 -d > old-ca.crt`.
2. Delete the Secret `<release>-ca`. cert-manager issues a new CA with a new key.
3. Give the clients a bundle of both: `cat old-ca.crt new-ca.crt > ca-bundle.crt`.
4. Renew the server certificate so that the new CA signs it: delete the Secret
   `<release>-tls`, or run `cmctl renew <release>-tls`.
5. Once every client has the bundle and the server serves the new certificate,
   give the clients `new-ca.crt` alone.

After a leak, skip the waiting: steps 2, 4 and 5 at once, then reconfigure the
clients. They are refused until they get the new CA, which is the point.

### Uninstall

cert-manager does not delete the Secrets of the certificates it issued, unless it
runs with `--enable-certificate-owner-ref`. After `helm uninstall`, the CA
Secret stays: reinstalling reuses it and clients keep working. Delete
`<release>-ca` and `<release>-tls` by hand to start from a new CA.

### Protecting the CA key

The Secret `<release>-ca` holds the CA private key. Anyone who can read it can
sign a certificate that clients accept, and impersonate vmk-engine. Restrict who
can read Secrets in the release namespace.

vmk-engine itself reads Secrets (`get`, `list`, `watch`) in `config.namespace`
to find workload kubeconfigs. When `config.namespace` is the release namespace,
the default, vmk-engine's ServiceAccount can therefore read the CA key. The
recommended install keeps the CA out of its reach: the release in its own
namespace (`vmk-system` in these examples), `config.namespace` set to the CAPI
namespace. vmk-engine keeps reading the kubeconfigs there, and gets its own
certificate through the volume mount, which needs no Secret permission.

## Configuring clients

A client is safe only if it verifies the server certificate. There are two ways
to make it do so: [trust the CA](#trust-the-ca-recommended) or
[pin a fingerprint](#pin-a-fingerprint). Disabling the check is not one of them.

### CA or pin?

Both stop a machine on the path from impersonating vmk-engine. They differ in
what they cost to run and in how they fail. **Give clients the CA.**

| | Trust the CA | Pin a fingerprint |
| --- | --- | --- |
| Protection against a man in the middle | full | full |
| Server certificate renewal (every 60 days) | nothing to do on the client | the pin changes: the client breaks unless the server key is frozen |
| Client configuration lasts | as long as the CA (10 years) | until the next renewal |
| Client code | the standard `ca` option | a hand-written check, with the pitfalls below |
| When it is done wrong | visible: connections fail | **silent**: connections work and nothing is checked |

The last row decides. A missing or wrong CA shows at once and gets fixed. A pin
implemented the natural way in Node is never checked, without any error (see the
[Node pitfalls](#node-pitfalls)), and a pin computed the wrong way rejects every
connection, which pushes people towards `insecure: true`.

A pin only adds something if the client must accept one precise key even when
the CA is compromised. With a CA dedicated to vmk-engine, which signs nothing
else, that gain is small. Pinning fits a certificate managed by hand, whose key
is kept across renewals.

### Never disable certificate verification

Every client has a switch that accepts any certificate:

| Client | Switch |
| --- | --- |
| XO | `insecure: true` |
| Node.js | `rejectUnauthorized: false`, or `NODE_TLS_REJECT_UNAUTHORIZED=0`, which disables the check for **every** connection of the process |
| curl | `-k`, `--insecure` |
| Go | `tls.Config{InsecureSkipVerify: true}` |

With it, the connection is still encrypted, but the client no longer knows who
it talks to. Encryption with an unknown party protects nothing against an
attacker who can be that party. Any machine on the path (a router, a firewall,
a proxy, a hypervisor's virtual switch, a compromised node) can then:

1. intercept XO's connection and answer with its own certificate, which XO
   accepts without checking;
2. decrypt the request and read the `API-Key` header;
3. open its own, normal, TLS connection to vmk-engine and forward the request,
   so that everything keeps working.

Neither XO nor vmk-engine sees anything: no error, no log, no failed request.
And the attacker keeps more than one request:

- **the API key is static**: captured once, it stays valid until it is changed,
  from anywhere that can reach vmk-engine;
- **the attacker can send its own requests**: list clusters, follow the event
  stream, scale or delete clusters;
- **the attacker can alter the responses** XO receives, and show XO users a
  state that is not the real one.

What `insecure: true` still protects against: someone who records traffic
without interfering. That is all. A URL in `https://` does not mean the API is
protected; it means the traffic is encrypted to someone.

#### Why it gets turned on, and what to do instead

`insecure: true` is almost always a way of silencing an error. Each error has a
real fix:

| Error | Cause | Fix |
| --- | --- | --- |
| Node `UNABLE_TO_VERIFY_LEAF_SIGNATURE`, `SELF_SIGNED_CERT_IN_CHAIN`; curl `unable to get local issuer certificate` | The client does not have the CA | Give it `ca.crt`, see [Trust the CA](#trust-the-ca-recommended) |
| Node `ERR_TLS_CERT_ALTNAME_INVALID`; curl `no alternative certificate subject name matches` | The client uses a name or IP missing from the certificate | Add it to `tls.dnsNames` or `tls.ipAddresses`, see [Certificate names](#certificate-names) |
| Node `CERT_HAS_EXPIRED`; curl `certificate has expired` | Renewal failed | `kubectl describe certificate <release>-tls`, see [Server certificate renewal](#server-certificate-renewal) |
| Verification fails right after a CA rotation | The client still has the old CA only | Give it the bundle, see [CA rotation](#ca-rotation) |

The only acceptable use of `-k` is a check through `kubectl port-forward` on your
own machine: the tunnel to the Kubernetes API is already encrypted and
authenticated, and the unchecked part never leaves `127.0.0.1`. See
[Debugging without TLS](#debugging-without-tls).

#### If it was used anyway

If a client ran with verification disabled across a network you do not fully
control, treat the API key as leaked: create a new key, update the Secret,
restart vmk-engine, and give XO the new key together with the CA.

### Trust the CA (recommended)

A CA has two parts, and only one of them leaves the cluster:

| Part | Used to | Where it goes |
| --- | --- | --- |
| Private key (`tls.key`) | **sign** certificates | stays in the Secret `<release>-ca`, never copied |
| Certificate (`ca.crt`) | **verify** that the CA signed a certificate | given to every client |

The CA certificate holds a name, a public key, validity dates and a signature:
it is public by design, like the CA certificates every operating system ships.
A client that has it can check vmk-engine's certificate but cannot sign
anything. Whoever gets the private key, on the other hand, can impersonate
vmk-engine (see [Protecting the CA key](#protecting-the-ca-key)).

The Secret `<release>-ca` holds both parts: `ca.crt`, `tls.crt` (the same
certificate) and `tls.key`. Extract `ca.crt` alone:

```bash
kubectl -n vmk-system get secret <release>-ca -o jsonpath='{.data.ca\.crt}' | base64 -d > vmk-engine-ca.crt
grep -c 'PRIVATE KEY' vmk-engine-ca.crt   # must print 0
```

Never hand over the whole Secret, a `kubectl get secret -o yaml` output, or a
copy of `tls.key`.

Transmit it out of band (configuration management, a copy by the administrator),
never by reading it from a first connection to vmk-engine: an attacker already on
the path at that moment would get their own certificate trusted.

**XO** proxies the API to vmk-engine from xo-server, a Node.js process.

- Per connection, the right way: xo-server passes the CA to the HTTPS agent of
  its proxy (`new https.Agent({ ca })`), with `rejectUnauthorized` left at its
  default, `true`. This needs a setting in XO where the administrator pastes the
  PEM. Check with the XO team whether the proxy already has one.
- Globally, without code changes: start xo-server with
  `NODE_EXTRA_CA_CERTS=/etc/xo/vmk-engine-ca.crt`. Every outgoing TLS connection
  of xo-server then also trusts this CA. It needs the file on the XO VM and a
  restart, and it extends the trust to all of xo-server's connections. It is
  acceptable as a stopgap.

**curl**, the load-test script included:

```bash
curl --cacert vmk-engine-ca.crt https://vmk-engine.vmk-system.svc/ping
CURL_CA_BUNDLE=vmk-engine-ca.crt VMK_URL=https://10.0.0.50:30443 hack/load-test-clusters.sh status
```

### Pin a fingerprint

The client accepts only a certificate whose fingerprint matches a stored one.
With the chart's cert-manager setup the server key changes at every renewal
(`rotationPolicy: Always`), so both kinds of fingerprint change every 60 days:
pinning needs `rotationPolicy: Never` or a certificate managed by hand.

Pin the public key (SPKI), which survives renewals that keep the key, and let the
client accept several pins (the current and the next) to switch without downtime:

```bash
# SPKI, base64
openssl x509 -in tls.crt -pubkey -noout | openssl pkey -pubin -outform der | openssl dgst -sha256 -binary | base64
# whole certificate, in the format of Node's cert.fingerprint256
openssl x509 -in tls.crt -noout -fingerprint -sha256
```

**curl** checks a pin even with `-k`, before sending anything:

```bash
curl -k --pinnedpubkey "sha256//<SPKI pin>" -H "API-Key: $KEY" https://10.0.0.50:30443/kubernetes/clusters
# wrong pin: curl: (90) SSL: public key does not match pinned public key
```

#### Node pitfalls

Both were reproduced against a running vmk-engine with Node 25.

- **`rejectUnauthorized: false` skips the pin.** Node does not call
  `checkServerIdentity` when the chain verification already failed, which is
  always the case with a certificate the client does not know. With
  `rejectUnauthorized: false` the request then goes through, API key included:
  a wrong pin got HTTP 200, and `checkServerIdentity` was never called. Keep
  `rejectUnauthorized: true` and pass the CA as `ca`.
- **`cert.pubkey` is not the SPKI.** For an EC key it holds the raw public point,
  so its hash never matches the openssl SPKI pin and every connection is
  refused. Hash the SPKI from `cert.raw` instead.

A pin check that works:

```js
import crypto from 'node:crypto'
import https from 'node:https'

const agent = new https.Agent({
  ca: caPem, // rejectUnauthorized stays true
  checkServerIdentity: (host, cert) => {
    const spki = new crypto.X509Certificate(cert.raw).publicKey
      .export({ type: 'spki', format: 'der' })
    const pin = crypto.createHash('sha256').update(spki).digest('base64')
    if (!pins.includes(pin)) return new Error('certificate pin mismatch')
  },
})
```

It needs the CA anyway: the pin can only add to the CA check, not replace it.

### Testing a client

A client configuration is proven only by a failure. Point the client at a server
presenting another certificate for the same name, signed by another CA, and check
that the request is refused **before** the API key is sent. A client that
accepts it would hand the key to any attacker on the path.

## Risks

| Client setting | Passive capture | Active machine on the path | API key |
| --- | --- | --- | --- |
| HTTP | read | read and modified | **exposed** |
| HTTPS, verification disabled (`insecure: true`, `-k`, `rejectUnauthorized: false`), no pin | protected | **trivial man-in-the-middle** | **exposed** |
| HTTPS, pin checked by code that never runs (see the [Node pitfalls](#node-pitfalls)) | protected | **trivial man-in-the-middle** | **exposed** |
| HTTPS, CA given to the client | protected | protected | protected |
| HTTPS, pin checked and tested | protected | protected | protected |

- **Disabling verification (`insecure: true`) without a pin cancels TLS against
  an active attacker.** A router, proxy or virtual switch on the path presents
  its own certificate, decrypts, reads the API key, and forwards to vmk-engine.
  Neither side notices, and the static key stays usable afterwards. See
  [Never disable certificate verification](#never-disable-certificate-verification).
- **A pin is worth what its test is worth.** Untested, it may silently never run
  (see the [Node pitfalls](#node-pitfalls)).
- **The CA or fingerprint must reach the client out of band.**
- **The CA key is the most sensitive secret of the deployment.** Whoever reads
  it can impersonate vmk-engine for every client until the CA is rotated.
- **TLS does not protect the endpoints.** A compromised node, XO VM or
  hypervisor (which can read VM memory) sees the traffic in clear and the keys.

## Notes

### Ingress

With TLS on, the Service behind the chart's Ingress speaks HTTPS. Ingress
controllers talk plain HTTP to their backends unless told otherwise: for
ingress-nginx, set the annotation
`nginx.ingress.kubernetes.io/backend-protocol: HTTPS`.

### Port naming

With TLS the container and Service ports are named `https` instead of `http`.
Service meshes and some tools detect the protocol from this name.

### Entropy

Keys are only as good as the randomness they come from. On a current Linux
kernel there is nothing to do: OpenSSL and Go use `getrandom()`, which blocks
until the kernel generator is seeded. Old advice (moving the mouse, `haveged`,
`/dev/random` over `/dev/urandom`, OpenSSL's `.rnd` file) no longer applies.

#### Nodes in virtual machines

A running VM generates good keys, cert-manager's included, as it runs on a node.
The kernel seeds its generator from several sources, so missing one is not a
problem:

- the CPU's `RDRAND` and `RDSEED` instructions, which Xen passes to guests when
  the host CPU has them (`grep -m1 -o rdrand /proc/cpuinfo`). CPU feature
  levelling in a pool of mixed hosts may hide them;
- timing jitter of the CPU itself, which kernels since 5.4 use to finish seeding
  on their own, with no device or user activity;
- interrupts, disk and network timings.

`getrandom()` blocks until the generator is seeded, which takes seconds after
boot (`journalctl -k | grep "crng init done"`). A program cannot get weak
randomness by accident. `/proc/sys/kernel/random/entropy_avail` is no longer an
indicator: since kernel 5.18 it reads 256 once seeded.

The real traps come from copying a VM's state, not from virtualisation itself:

- **cloning a VM image or template that already holds keys**: every clone
  shares them. Generate keys after each instance boots, never in the image.
  cert-manager does so in the running cluster;
- **reverting to a snapshot taken with memory, or resuming several copies of a
  suspended VM**: each copy restarts from the same generator state and may draw
  the same numbers for a while. Recent kernels reseed when the hypervisor
  signals the copy (VM generation ID), but do not count on it under Xen. Avoid
  memory snapshots of production nodes; after a revert, reboot the node and
  renew the certificates it issued (`cmctl renew <release>-tls`).

How serious is it? Low, in normal operation: nothing to do on a node that boots
and runs normally. The risk is limited to the moments right after such a copy.
Even then, Go and recent OpenSSL derive each ECDSA signature nonce from the
private key and the message as well as from randomness, so signatures do not
leak the key when randomness repeats.

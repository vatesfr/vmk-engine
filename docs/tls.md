# TLS

vmk-engine serves its API over HTTPS and authenticates its clients with
certificates (mutual TLS). This page covers the server side, the certificate
lifecycle of both ends, and how clients (XO in particular) must be configured.
**TLS only protects the client if it verifies the server certificate.** A client
with `insecure: true`, or any other way of skipping that check, sends its
requests to whoever sits on the network path and believes the answers: read
[Never disable certificate verification](#never-disable-certificate-verification)
before configuring a client.

## What TLS protects

Without TLS, anything on the network path between the client and vmk-engine can
read and modify requests: routers, firewalls, proxies, the hypervisor's virtual
switch, the CNI overlay between nodes.

With TLS and a client that verifies the certificate:

- the requests, the headers and the responses are encrypted;
- any modification, replay or reordering of the traffic breaks the connection;
- a machine on the path cannot impersonate vmk-engine: it does not hold the
  private key matching a certificate the client trusts.

With client certificates, in any case:

- only a client holding the private key of a certificate signed by the client
  CA can call the `/kubernetes` routes. The key never leaves the client: the
  handshake proves it holds it without sending it, so a captured exchange
  cannot be replayed;
- each client has its own identity (Common Name or SAN), which
  `--allowed-client-names` can restrict.

TLS does not protect against:

- a compromised endpoint: the node running vmk-engine, the XO VM, or a
  hypervisor that can read their memory;
- traffic analysis: IPs, ports, server name (SNI), sizes and timing stay visible;
- denial of service: a machine on the path can still drop or reset connections.

## Server setup

TLS and client certificates are on by default. The binary refuses to start
without a server certificate unless `--no-tls` is given, and without a client CA
unless `--no-client-auth` is given. The chart sets `tls.enabled: true` and
`tls.clientAuth.enabled: true`. See [Debugging without TLS](#debugging-without-tls)
to turn them off.

### With cert-manager (default)

cert-manager is already installed on a Cluster API management cluster
(`clusterctl init` installs it). The chart creates its own issuers and does not
reuse those of the CAPI providers, which `clusterctl upgrade` manages.

```bash
helm upgrade --install vmk-engine ./charts/vmk-engine \
  --namespace capi-system \
  --set 'tls.ipAddresses={10.0.0.50}'   # names or IPs clients use, see below
```

For the server, the chart creates four cert-manager objects:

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

For the clients, see [Client certificates](#client-certificates).

### With an existing Secret

Set `tls.existingSecret` to a `kubernetes.io/tls` Secret in the release
namespace. No cert-manager object is created; renewal is yours.

```bash
kubectl -n capi-system create secret tls vmk-engine-tls --cert=tls.crt --key=tls.key
helm upgrade --install vmk-engine ./charts/vmk-engine \
  --namespace capi-system \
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
subjectAltName=DNS:vmk-engine,DNS:vmk-engine.capi-system.svc,DNS:vmk-engine.capi-system.svc.cluster.local,IP:10.0.0.50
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
http_server --tls-cert-file=/path/tls.crt --tls-key-file=/path/tls.key \
  --client-ca-file=/path/client-ca.crt --allowed-client-names=xo
```

The certificate flags are required, unless `--no-tls` is given, and
`--client-ca-file` unless `--no-client-auth` is given. The files are loaded at
startup, so a missing or invalid file stops the server at once.

### Debugging without TLS

`--no-tls` serves plain HTTP, without authentication. The server logs a warning
and refuses the flag together with a certificate or client CA flag. With Helm,
`tls.enabled=false` passes it, the Service goes back to port 80 and the install
notes print a warning. `make run-local` and the local manifest
`k8s/deployment.yaml` use it.

`--no-client-auth` keeps HTTPS but serves the `/kubernetes` routes without
client certificates; `tls.clientAuth.enabled=false` passes it. Anyone who
reaches the Service can then manage the clusters.

Keep it to `127.0.0.1` or to a proxy that terminates TLS in front of the
Service. To inspect a server running with TLS, there is no need to turn it off:

```bash
kubectl -n capi-system port-forward svc/vmk-engine 8443:443
curl -k --cert xo.crt --key xo.key https://127.0.0.1:8443/kubernetes/clusters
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
kubectl -n capi-system get certificate
kubectl -n capi-system describe certificate <release>-tls
```

### CA rotation

The CA lasts 10 years. Rotate it before it expires, or at once if its key may
have leaked. Clients must trust the old and the new CA during the switch:

1. Save the current CA: `kubectl -n capi-system get secret <release>-ca -o jsonpath='{.data.ca\.crt}' | base64 -d > old-ca.crt`.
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
Secrets stay: reinstalling reuses them and clients keep working. Delete
`<release>-ca`, `<release>-tls`, `<release>-client-ca` and the
`<release>-client-<name>` Secrets by hand to start from new CAs.

### Protecting the CA key

The Secret `<release>-ca` holds the CA private key. Anyone who can read it can
sign a certificate that clients accept, and impersonate vmk-engine. The Secret
`<release>-client-ca` holds the client CA key: anyone who can read it can sign a
client certificate and call the API. Restrict who can read Secrets in the
release namespace. The pod mounts only the client CA certificate, never its key.

vmk-engine itself reads Secrets (`get`, `list`, `watch`) in `config.namespace`
to find workload kubeconfigs. When `config.namespace` is the release namespace,
the default, vmk-engine's ServiceAccount can therefore read the CA keys. To keep
the CAs out of its reach, install the release in another namespace than the CAPI
resources and set `config.namespace` to the CAPI namespace.

## Client certificates

Every `/kubernetes` route requires a client certificate signed by the client CA.
The server asks for a certificate during the handshake without requiring it, so
that the kubelet probes reach `/ping`:

| The client sends | Result |
| --- | --- |
| no certificate | `/ping` and `/swagger/` answer; `/kubernetes` routes get `401` |
| a certificate signed by another CA, or expired | the handshake fails |
| a certificate signed by the client CA, name not in `--allowed-client-names` | `403` |
| a certificate signed by the client CA, name allowed (or no list) | the request is served |

The certificate needs the `clientAuth` extended key usage. Its identity is its
Common Name, else its first URI SAN, else its first DNS SAN.

### With cert-manager (default)

The chart creates a client CA, separate from the server CA, and one client
certificate per name of `tls.clientAuth.certManager.clients` (`[xo]` by default):

```
Issuer <release>-client-selfsigned ─> Certificate <release>-client-ca   (CA, 10 years)
                                        └─> Issuer <release>-client-ca ─> Certificate <release>-client-xo (30 days, bootstrap)
```

The client copies its certificate once, then renews it itself: see
[Client certificate renewal](#client-certificate-renewal).

A separate CA matters: with a single CA, any certificate issued by
`<release>-ca` for another purpose, or by someone allowed to create
`Certificate` objects on that Issuer, would be a valid client.

Hand the certificate over to XO out of band, with the server CA:

```bash
kubectl -n capi-system get secret <release>-client-xo -o jsonpath='{.data.tls\.crt}' | base64 -d > xo.crt
kubectl -n capi-system get secret <release>-client-xo -o jsonpath='{.data.tls\.key}' | base64 -d > xo.key
kubectl -n capi-system get secret <release>-ca -o jsonpath='{.data.ca\.crt}' | base64 -d > vmk-engine-ca.crt
```

`xo.key` is a credential: whoever holds it can manage the clusters until the
certificate expires.

### With an existing CA

A customer that already runs a PKI keeps it: set
`tls.clientAuth.certManager.enabled=false` and
`tls.clientAuth.existingCASecret` to a Secret holding the CA bundle (public
certificates only, never a key) under `tls.clientAuth.existingCASecretKey`
(`ca.crt` by default). Its PKI then issues and renews the client certificates.

```bash
kubectl -n capi-system create secret generic vmk-engine-client-ca --from-file=ca.crt=customer-ca.crt
helm upgrade --install vmk-engine ./charts/vmk-engine \
  --namespace capi-system \
  --set tls.clientAuth.certManager.enabled=false \
  --set tls.clientAuth.existingCASecret=vmk-engine-client-ca \
  --set 'tls.clientAuth.allowedClientNames={xo.example.com}'
```

- Trusting a whole company CA accepts every certificate it issued, to people
  and to other services. Prefer a dedicated intermediate CA: vmk-engine accepts
  it as a trust anchor without its root. Set `allowedClientNames` in any case.
- When the bundle holds only the root, clients must send their intermediate
  certificates along with their own.
- `allowedClientNames` matches Common Names, DNS SANs and URI SANs, such as
  SPIFFE IDs (`spiffe://example.com/xo`).

### Client certificate renewal

XO runs outside the cluster, so cert-manager cannot hand it a renewed
certificate. Clients renew their own certificate through vmk-engine, which asks
cert-manager to sign it. vmk-engine never holds the client CA key.

1. The client generates a **new** private key and a certificate signing request
   (CSR) with exactly the subject and subject alternative names of its current
   certificate. The key never leaves the client.
2. Before its current certificate expires, it sends the CSR, authenticated with
   that certificate:

   ```bash
   openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
     -keyout xo-new.key -out xo-new.csr -subj "/CN=xo"
   jq -n --rawfile csr xo-new.csr '{csr: $csr}' |
     curl --cacert vmk-engine-ca.crt --cert xo.crt --key xo.key \
       -H 'Content-Type: application/json' --data @- \
       https://vmk-engine.capi-system.svc/kubernetes/client-certificate |
     jq -r .certificate > xo-new.crt
   ```

3. vmk-engine checks the request, creates a cert-manager `CertificateRequest`
   on the client CA Issuer, waits up to 30 seconds for the signature, deletes
   the `CertificateRequest` and answers `{"certificate": "<PEM>", "not_after": "..."}`.
4. The client switches to the new key and certificate.

vmk-engine refuses (`422`) a request that:

- changes the subject or any subject alternative name (DNS, IP, email, URI):
  a client cannot obtain another identity, nor add one;
- reuses the key of the current certificate;
- carries any extension other than subject alternative names: vmk-engine sets
  the usages (`client auth`) and the duration itself;
- uses an RSA key under 2048 bits, or a key type other than RSA, ECDSA (P-256,
  P-384, P-521) or Ed25519.

The issuer answers `503` when it refuses or fails to sign, `504` when it does not
sign within 30 seconds.

**Lifetimes.** Renewed certificates last `tls.clientAuth.renewal.duration`
(30 days by default). Clients should renew once a third of the lifetime is
left, which leaves 10 days to retry. vmk-engine logs a warning, at most once an
hour per certificate, when a client connects with less than a quarter of its
certificate lifetime left, that is when it missed its renewal:

```
WARN Client certificate expires soon: renew it client=xo serial=... not_after=...
```

**Bootstrap and recovery.** The first certificate comes from the
`<release>-client-<name>` Secret, copied to the client once. cert-manager keeps
that Secret valid, so a client whose certificate expired (an XO VM turned off
for a month) is recovered by copying the Secret again. An expired certificate
fails the handshake, renewal route included. SSE streams already open stay open
until they reconnect.

**Approval.** cert-manager approves the `CertificateRequest`s of its own issuers
by default. If the cluster runs approver-policy, or cert-manager with its
approver disabled, add a policy that approves the `CertificateRequest`s of the
vmk-engine ServiceAccount on the client CA Issuer, for `client auth` and
`digital signature` usages only; otherwise renewals time out.

**Permissions.** vmk-engine gets `create`, `get` and `delete` on
`certificaterequests` in the release namespace. With them, it can have the
client CA sign any certificate: it is the server that trusts this CA, so this
gives it nothing it does not already decide.

**Without the chart**, pass `--client-cert-issuer`, `--client-cert-issuer-kind`
(`Issuer` or `ClusterIssuer`), `--client-cert-namespace` and
`--client-cert-duration`. Without `--client-cert-issuer`, the route does not
exist.

**With an existing CA**, renewal needs a cert-manager issuer of that CA, for
example a Vault or Venafi issuer of the customer PKI: set
`tls.clientAuth.renewal.issuerRef`. Otherwise set
`tls.clientAuth.renewal.enabled=false` and let that PKI renew the certificates.

### Client CA rotation

vmk-engine reloads the client CA bundle when it changes, without a restart, and
keeps the previous one when the new file is invalid. To rotate without downtime:

1. Put the old and the new CA in the bundle. With `existingCASecret`, update
   the Secret; with cert-manager, copy the current CA certificate to a Secret,
   then switch to `existingCASecret` for the duration of the rotation.
2. Issue new client certificates from the new CA and install them on the clients.
3. Remove the old CA from the bundle.

### Revoking a client

There is no CRL or OCSP check. To cut a client off:

- remove its name from `allowedClientNames`, which restarts the pod; or
- rotate the client CA without the bundle step, and reissue the certificates of
  the other clients.

Removing the client from `allowedClientNames` also stops its renewals: the
route requires an allowed certificate. Without that, a leaked key can be renewed
indefinitely; short lifetimes do not limit that exposure, they limit how long a
key stays usable once its holder stops renewing.

## Configuring clients

A client is safe only if it verifies the server certificate. There are two ways
to make it do so: [trust the CA](#trust-the-ca-recommended) or
[pin a fingerprint](#pin-a-fingerprint). Disabling the check is not one of them.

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
2. decrypt and read XO's requests: cluster parameters, the XO user IDs they carry;
3. answer in vmk-engine's place, or drop the requests.

The client certificate limits the damage: the attacker cannot forward XO's
requests to vmk-engine, nor send its own, because the handshake with vmk-engine
requires the private key of XO's certificate, which XO never sends. But:

- **the attacker controls what XO sees**: it can show XO users a state that is
  not the real one, or claim that a cluster was created, scaled or deleted when
  nothing happened;
- **XO's actions never reach vmk-engine**, without any error on XO's side;
- **the requests are read**, with whatever they carry.

What `insecure: true` still protects against: someone who records traffic
without interfering. That is all. A URL in `https://` does not mean the client
is protected; it means the traffic is encrypted to someone.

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
control, assume what it showed may have been forged: compare the clusters and
their state in vmk-engine with what XO displays. The client key itself did not
leak, since the handshake never sends it.

### Trust the CA (recommended)

Give the client the server CA certificate, the public part only, along with its
own certificate and key (see [Client certificates](#client-certificates)):

```bash
kubectl -n capi-system get secret <release>-ca -o jsonpath='{.data.ca\.crt}' | base64 -d > vmk-engine-ca.crt
```

Transmit it out of band (configuration management, a copy by the administrator),
never by reading it from a first connection to vmk-engine: an attacker already on
the path at that moment would get their own certificate trusted.

**XO** proxies the API to vmk-engine from xo-server, a Node.js process.

- xo-server passes the CA and its client certificate to the HTTPS agent of its
  proxy (`new https.Agent({ ca, cert, key })`), with `rejectUnauthorized` left
  at its default, `true`. This needs settings in XO where the administrator
  pastes the PEMs. The client certificate has no global equivalent of
  `NODE_EXTRA_CA_CERTS`: XO needs this per-connection setting in any case.
- `NODE_EXTRA_CA_CERTS=/etc/xo/vmk-engine-ca.crt` makes every outgoing TLS
  connection of xo-server trust the server CA, without code changes for that
  part. It extends the trust to all of xo-server's connections: a stopgap at most.

**curl**:

```bash
curl --cacert vmk-engine-ca.crt https://vmk-engine.capi-system.svc/ping
curl --cacert vmk-engine-ca.crt --cert xo.crt --key xo.key \
  https://vmk-engine.capi-system.svc/kubernetes/clusters
```

### Pin a fingerprint

The client accepts only a certificate whose fingerprint matches a stored one.
It is as safe as trusting the CA, but less convenient here:

- with cert-manager the server key changes at every renewal
  (`rotationPolicy: Always`), so both kinds of fingerprint change every 60 days;
- pinning fits a certificate managed by hand, with a key kept across renewals.

Pin the public key (SPKI), which survives renewals that keep the key, and let the
client accept several pins (the current and the next) to switch without downtime:

```bash
# SPKI, base64
openssl x509 -in tls.crt -pubkey -noout | openssl pkey -pubin -outform der | openssl dgst -sha256 -binary | base64
# whole certificate, in the format of Node's cert.fingerprint256
openssl x509 -in tls.crt -noout -fingerprint -sha256
```

**Node pitfall.** Setting `rejectUnauthorized: false` to accept a self-signed
certificate, then checking the fingerprint in `checkServerIdentity`, does not
work: Node does not call `checkServerIdentity` when the chain verification
already failed, and `rejectUnauthorized: false` lets the connection through. The
pin is never checked, without any error. Keep `rejectUnauthorized: true` and pass
the certificate as `ca`, then check the pin in `checkServerIdentity` if you want
both.

### Testing a client

A client configuration is proven only by a failure. Point the client at a server
presenting another certificate for the same name, signed by another CA, and check
that the request is refused **before** anything is sent. A client that accepts
it would send its requests to any attacker on the path and trust the answers.

## Risks

| Client setting | Passive capture | Active machine on the path | Access to vmk-engine |
| --- | --- | --- | --- |
| HTTP (`--no-tls`) | read | read and modified | **open to anyone** |
| HTTPS, `--no-client-auth` | protected | depends on the client setting below | **open to anyone** |
| HTTPS with client certificates, verification disabled (`insecure: true`, `-k`, `rejectUnauthorized: false`), no pin | protected | **XO's view forged, its actions dropped** | key holders only |
| HTTPS with client certificates, pin checked by code that never runs (see the Node pitfall) | protected | **XO's view forged, its actions dropped** | key holders only |
| HTTPS with client certificates, CA given to the client | protected | protected | key holders only |
| HTTPS with client certificates, pin checked and tested | protected | protected | key holders only |

- **Disabling verification (`insecure: true`) without a pin cancels TLS against
  an active attacker for the client.** A router, proxy or virtual switch on the
  path presents its own certificate, reads XO's requests and answers in
  vmk-engine's place. It cannot reach vmk-engine with XO's identity, but XO
  users see what the attacker wants. See
  [Never disable certificate verification](#never-disable-certificate-verification).
- **The client key is the credential.** Whoever holds a client key and its
  certificate can manage the clusters until the certificate expires or the
  client is removed from `allowedClientNames`.
- **A pin is worth what its test is worth.** Untested, it may silently never run.
- **The CA or fingerprint must reach the client out of band.**
- **The CA keys are the most sensitive secrets of the deployment.** Whoever
  reads the server CA key can impersonate vmk-engine for every client; whoever
  reads the client CA key can call the API. Both hold until the CA is rotated.
- **TLS does not protect the endpoints.** A compromised node, XO VM or
  hypervisor (which can read VM memory) sees the traffic in clear and the keys.

## Notes

### Ingress

With TLS on, the Service behind the chart's Ingress speaks HTTPS and expects
client certificates. An Ingress that terminates TLS loses the client
certificate: vmk-engine sees the controller, not XO, and answers `401`. Pass TLS
through to the pod instead, for ingress-nginx with the annotation
`nginx.ingress.kubernetes.io/ssl-passthrough: "true"` (the controller must run
with `--enable-ssl-passthrough`). Prefer a `LoadBalancer` or `NodePort` Service,
which forwards TCP as is.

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

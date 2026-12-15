---
title: "HMAC in Istio: Series 1/2 - Understanding HMAC and Its Role in mTLS"
date: 2026-04-10
draft: false
tags: ["hmac", "cryptography", "mtls", "security", "tls"]
categories: ["security"]
author: "Service Mesh Blog"
description: "Series 1/2 of our HMAC series: Learn how HMAC (Hash-Based Message Authentication Code) works, where it actually appears in Istio's TLS 1.3 mTLS (the key schedule and the Finished message), and what protects each record instead (an AEAD tag)."
ShowToc: true
TocOpen: false
---

## What is HMAC?

**HMAC** stands for **Hash-Based Message Authentication Code**. It's a cryptographic technique that computes a unique "fingerprint" of a message using a secret key and a hash function. This fingerprint proves two critical things:

1. **Authenticity**: The message came from someone who knows the secret key
2. **Integrity**: The message hasn't been modified since it was created

Think of HMAC like a tamper-evident seal on an envelope. When you seal an envelope with a special lock that only you and the recipient have a key for, anyone who opens it will break the seal—and you'll immediately know someone tampered with it.

---

## How HMAC Works: Step by Step

HMAC combines three core components:

1. **A secret key** (known only to sender and receiver)
2. **A hash function** (like SHA-256)
3. **The message** being authenticated

### The Algorithm

HMAC follows the standard defined in [RFC 2104](https://tools.ietf.org/html/rfc2104):

```
HMAC(K,M) = H((K' XOR opad) || H((K' XOR ipad) || M))
```

Where **K'** is the key padded or truncated to the hash function's block size:
- If `len(K) > blocksize`: K' = H(K)
- If `len(K) ≤ blocksize`: K' = K || zeros (zero-padded to blocksize)

Where:
- `K`, `K'` = secret key (K' is K padded/truncated to hash block size)
- `M` = message
- `H` = hash function (SHA-256 = 64-byte blocks, SHA-512 = 128-byte blocks, etc.)
- `XOR` = bitwise exclusive OR operation (result is 1 only if bits differ)
- `ipad` = inner padding constant (byte 0x36 repeated for entire block size)
- `opad` = outer padding constant (byte 0x5C repeated for entire block size)
- `||` = concatenation (joining data together)

This looks complex, but the concept is simple: apply the hash function twice with different key padding to prevent certain attacks.

**What does XOR mean?**

XOR (exclusive OR) is a bitwise operation that combines each byte of the key with each byte of the padding:

```
Example: Combine one byte of key with ipad
Key byte:     0x7A (binary: 0111 1010)
ipad byte:    0x36 (binary: 0011 0110)
Result:       0x4C (binary: 0100 1100)

XOR rule: result bit is 1 only if input bits are different
  0 XOR 0 = 0
  0 XOR 1 = 1
  1 XOR 0 = 1
  1 XOR 1 = 0
```

In practice, this is done for every byte in the key simultaneously, producing a padded key that's "mixed" with the padding constants.

### Concrete Example

Let's walk through a real scenario with actual numbers.

**Setup (both parties know):**
- Shared secret key: `mysecret123`
- Message: `"Hello Bob, transfer $100"`
- Hash function: SHA-256

**Step 1: Prepare the Key**

```
Original key: "mysecret123" (11 bytes)
SHA-256 block size is 64 bytes (its output is 32 bytes,
but HMAC pads the key to the BLOCK size)
Pad key to 64 bytes:
  "mysecret123" + 53 zero bytes = 64 bytes total
```

**Step 2: Compute Inner Hash**

```
Create inner-padded key by XORing with ipad (0x36):
padded_key XOR ipad = 64 bytes (each byte XORed with 0x36)

Concatenate with message:
(padded_key XOR ipad) || "Hello Bob, transfer $100"

Hash the result:
H_inner = SHA256((padded_key XOR ipad) || message)
        = a3f4b2c7d1e8... (32-byte digest, illustrative value)
```

**Step 3: Compute Outer Hash**

```
Create outer-padded key by XORing with opad (0x5C):
padded_key XOR opad = 64 bytes (each byte XORed with 0x5C)

Concatenate with inner hash result:
(padded_key XOR opad) || H_inner

Hash again:
HMAC = SHA256((padded_key XOR opad) || H_inner)
     = 7c2e9f1a5b3d... (32-byte digest, illustrative value)
```

**Step 4: Send Message with HMAC**

```
Message:  "Hello Bob, transfer $100"
HMAC:     "7c2e9f1a5b3d..."
Sender transmits both together
```

---

## Verification: How the Receiver Checks Authenticity

When the recipient receives the message, they verify it hasn't been tampered with:

**Bob's verification process:**

```
1. Bob receives:
   Message: "Hello Bob, transfer $100"
   HMAC:    "7c2e9f1a5b3d..."

2. Bob knows the secret key: "mysecret123"

3. Bob recomputes the HMAC using the exact same algorithm:
   HMAC_computed = HMAC-SHA256("mysecret123", 
                               "Hello Bob, transfer $100")
                 = "7c2e9f1a5b3d..."

4. Bob compares:
   Received HMAC:  "7c2e9f1a5b3d..."
   Computed HMAC:  "7c2e9f1a5b3d..."
   
   They match! ✓
   
   Conclusion: Message is authentic and unmodified
```

### What Happens if the Message is Tampered With?

```
Attacker intercepts and modifies the message:
Original: "Hello Bob, transfer $100"
Modified: "Hello Bob, transfer $1,000,000"

Attacker sends:
Message: "Hello Bob, transfer $1,000,000"
HMAC:    "7c2e9f1a5b3d..." (original, unchanged)

Bob receives and verifies:

1. Bob recomputes HMAC with the received message:
   HMAC_computed = HMAC-SHA256("mysecret123",
                               "Hello Bob, transfer $1,000,000")
                 = "5a1b3d7e2c9f..." (different!)

2. Bob compares:
   Received HMAC:  "7c2e9f1a5b3d..."
   Computed HMAC:  "5a1b3d7e2c9f..."
   
   They DON'T match! ✗
   
   Conclusion: Message was tampered with!
   Action: REJECT the message
```

The attacker cannot fix the HMAC because they don't know the secret key.

---

## Why Two Hash Operations?

You might wonder: why not just hash the message once with the key?

The RFC 2104 design uses two hash operations with different key padding for important security reasons:

### 1. Length Extension Attack Prevention

Some hash functions are vulnerable to **length extension attacks**. An attacker can:
- Know the hash output of a message
- Append additional data
- Compute the hash of the extended message without knowing the original key

```
Original: H(key || message) = abc123...
Attacker: Appends " || malicious_data"
Attacker: Computes H(key || message || malicious_data)
Attack: Works because hash functions process data sequentially
```

The outer hash with a different padding breaks this:

```
HMAC: H((K' XOR opad) || H((K' XOR ipad) || message))
Even if attacker knows H((K' XOR ipad) || message), they can't compute
the outer hash without knowing K' for opad-padding
Attack prevented ✓
```

### 2. Two Independent-Looking Keys

The key *is* fed to the hash function: `K' XOR ipad` and `K' XOR opad` are hashed directly. What the two different constants buy is that the inner and outer hash calls run under two different derived keys. That structure is what the HMAC security proof relies on, and it is why HMAC stays a secure MAC even with hash functions whose collision resistance has been broken (see the MD5 and SHA-1 note below).

---

## Key Properties of HMAC

| Property | What It Means |
|----------|--------------|
| **Deterministic** | Same key + message always produces the same HMAC output |
| **Key stays secret** | Seeing messages and their HMACs does not reveal the key. The message itself is usually sent in the clear next to the tag: HMAC gives no confidentiality |
| **Avalanche effect** | Changing even 1 bit in the message completely changes the HMAC |
| **Fixed output** | HMAC-SHA256 always produces 32 bytes, regardless of message size |
| **Fast** | Much faster than public-key cryptography (signatures) |
| **Requires shared secret** | Both parties must know the secret key to verify |
| **Unforgeable** | Without the key, an attacker cannot create a valid HMAC |

---

## HMAC vs Other Cryptographic Techniques

### HMAC vs Encryption

```
Encryption (e.g., AES-256):
├─ Purpose: Hide message content
├─ Example: "transfer $100" → encrypted bytes (gibberish)
└─ Problem: Doesn't prove who sent it or if it was modified

HMAC:
├─ Purpose: Prove authenticity and detect tampering
├─ Example: Message remains readable, but has a fingerprint
└─ Problem: Doesn't hide the message content

Authenticated Encryption with Associated Data (AEAD):
├─ Purpose: Hide content AND prove authenticity in one primitive
├─ Example: AES-GCM, ChaCha20-Poly1305 (used by TLS 1.3)
├─ Note: the integrity tag comes from GHASH or Poly1305, not HMAC
└─ Benefit: Security + Privacy, with no way to combine them wrongly
```

In practice, use an **AEAD**. If you ever have to build it yourself from a cipher plus HMAC, use **encrypt-then-MAC** (compute the HMAC over the ciphertext and verify it before decrypting). The older MAC-then-encrypt order used by TLS CBC suites led to padding-oracle attacks such as Lucky 13.

### HMAC vs Digital Signature

```
HMAC:
├─ Key type: Symmetric (secret, shared)
├─ Who can verify: Only sender and receiver
├─ Speed: Very fast
├─ Use case: Private communication between two parties
└─ Example: API authentication, TLS connections

Digital Signature (public-key cryptography):
├─ Key type: Asymmetric (public/private pair)
├─ Who can verify: Anyone with the public key
├─ Speed: Slower
├─ Use case: Proving identity to the world
└─ Example: JWT tokens, digital certificates
```

**Why is HMAC fast and Digital Signatures slow?**

HMAC uses **hash functions** (like SHA-256), which are designed for speed—they're simple sequential operations combining data with XOR. Both parties have the same secret, so no complex math is needed.

Digital Signatures use **public-key cryptography** (RSA, ECDSA), which relies on mathematically hard problems (factoring huge numbers, elliptic curve discrete logarithms). Both signing and verification require expensive operations:
- **RSA**: modular exponentiation with massive numbers
- **ECDSA**: elliptic curve scalar multiplication
- These are 100-1000x slower than hash functions

The tradeoff: HMAC is lightweight and fast, but only works between two parties who share the secret. Signatures are slower but prove identity publicly—anyone can verify your signature using your public key.

**Summary table:**

| Feature | HMAC | Digital Signature |
|---------|------|-------------------|
| Keys | Symmetric (shared secret) | Asymmetric (public/private) |
| Verification audience | Sender + receiver only | Anyone (public proof) |
| Speed | Fast (hash-based) | Slow (public-key math) |
| Proves sender identity | To receiver only | To everyone |
| Non-repudiation | No | Yes |
| Typical use | Point-to-point security | Public authentication |

---

## How is the HMAC Secret Key Shared?

This is a critical question: **if both client and server need the same secret key, how do they share it securely?** There are two main approaches:

### 1. Pre-Shared Key (PSK) - Out-of-Band Distribution

For simple use cases (API authentication, webhook signing), the secret is shared beforehand:

```
Setup (before any communication):
1. Server generates a secret key: "api_key_12345"
2. Server gives it to the client through a secure channel:
   - In person
   - Email with encryption
   - A secrets manager (Vault, AWS Secrets Manager, Kubernetes
     Secrets with encryption at rest)

Once shared:
3. Client and server both have the same secret
4. Client computes HMAC using the secret
5. Server verifies HMAC using the same secret

Example: AWS Signature Version 4
- Your SDK holds a secret access key, ideally a TEMPORARY one
  issued by STS (an IAM role, IRSA, EKS Pod Identity, SSO)
- It derives a signing key from it with a chain of HMAC-SHA256 calls
- It signs each request with HMAC-SHA256
- AWS recomputes the signature and compares
```

**Problem**: If the secret is compromised, requests can be forged until it is revoked or expires. That is why short-lived credentials beat long-term access keys in `~/.aws/credentials`.

### 2. TLS Handshake - Dynamic Key Derivation (More Secure)

For encrypted connections (HTTPS, mTLS), the secret is **derived during the handshake** instead of being pre-shared:

```
TLS Handshake Process:
1. Client and server don't know a shared secret yet
2. They perform a key exchange (Diffie-Hellman, ECDH):
   - Each side generates a random number
   - They exchange public values (not secrets)
   - Both compute the same "shared secret" mathematically
   
3. Derive the session keys with a KDF (in TLS 1.3 this is HKDF,
   which is built from HMAC):
   traffic_keys = HKDF(shared_secret, handshake transcript)
   - Both sides compute the same keys
   - They're unique to this connection
   - They're never transmitted

4. Protect records with those keys. In TLS 1.3 that means an
   AEAD cipher (AES-GCM or ChaCha20-Poly1305), not a per-record HMAC.

Benefits:
- No pre-shared secret needed
- Keys are unique per connection
- If one session's keys leak, only that session is affected
- Forward secrecy: because the (EC)DHE values are ephemeral,
  a later compromise of the LONG-TERM private key (for example
  the workload certificate key) does not expose past session keys
```

**Istio's Approach**: Uses TLS handshakes with mTLS, so session keys are derived automatically. You don't manually manage secrets.

---

## HMAC Security Strength

The security of HMAC depends on two factors:

### 1. Key Size

```
HMAC-SHA-256 with:
├─ 128-bit key (16 bytes):  128 bits of security
├─ 256-bit key (32 bytes):  256 bits of security
└─ Shorter keys: Proportionally weaker

What does 128 bits of security mean?
└─ Requires ~2^128 attempts to forge a valid HMAC
  = ~340,000,000,000,000,000,000,000,000,000,000 attempts
  = Billions of years on current hardware
```

### 2. Hash Function Quality

```
HMAC-MD5:      Avoid in new designs (128-bit output)
HMAC-SHA-1:    Avoid in new designs (160-bit output)
HMAC-SHA-256:  Current standard (256-bit output)
HMAC-SHA-512:  For extra margin (512-bit output)
```

The collision attacks on MD5 and SHA-1 do **not** directly break HMAC-MD5 or HMAC-SHA-1 as MACs, because HMAC doesn't rely on collision resistance ([RFC 6151](https://www.rfc-editor.org/rfc/rfc6151) discusses this for MD5). They are deprecated for hygiene and compliance reasons: weak underlying hashes, smaller security margins, and auditors who reject them on sight.

**Best practice**: Use **HMAC-SHA-256** or **HMAC-SHA-512** with keys of 128 bits or larger.

---

## Where HMAC is Used

HMAC is fundamental to modern internet security:

- **TLS 1.3 (and HTTPS on top of it)**: HMAC is inside the key schedule (HKDF) and the Finished message. Records are protected by an AEAD, not HMAC.
- **TLS 1.2 and older**: HMAC is inside the PRF, and legacy CBC cipher suites also put an HMAC in every record.
- **APIs**: Request signing uses HMAC (e.g., AWS Signature V4, webhook signatures)
- **Tokens**: JWTs signed with `HS256` are HMAC-SHA256
- **Kafka**: SCRAM authentication and delegation tokens use HMAC to authenticate *clients*. Individual messages are not MAC'd.
- **Wireless**: WPA2/WPA3 use HMAC-based key derivation and integrity checks
- **Service Meshes**: Istio's mTLS uses HMAC in the TLS 1.3 key schedule and handshake, as described below

---

## Where HMAC Shows Up in Istio mTLS

Now that we understand HMAC, let's see where it actually appears when Istio secures traffic. The short version: **HMAC authenticates the handshake and derives the keys; an AEAD authenticates every record.**

### Istio's mTLS Architecture

In sidecar mode the application never speaks TLS itself. Each app talks plaintext to its own sidecar over localhost, and the two sidecars run mTLS between them. (In ambient mode, ztunnel plays the sidecar's role for L4 traffic.)

```mermaid
graph LR
    A["Client app<br/>(e.g., frontend)"] -->|plaintext, localhost| B["Client Envoy<br/>sidecar"]
    B -->|"mTLS (TLS 1.3)"| C["Server Envoy<br/>sidecar"]
    C -->|plaintext, localhost| D["Server app<br/>(e.g., backend)"]

    style B fill:#4f46e5,color:#fff
    style C fill:#4f46e5,color:#fff
    style A fill:#ec4899,color:#fff
    style D fill:#10b981,color:#fff
```

Envoy (BoringSSL) negotiates TLS 1.3 when both peers support it, which is the case for Envoy-to-Envoy and ztunnel connections. If TLS 1.2 is used, Istio's default mesh cipher suites are AES-GCM suites, which are also AEAD: the same record protection as TLS 1.3, with no per-record HMAC.

### HMAC Inside the TLS 1.3 Handshake

TLS 1.3 ([RFC 8446](https://www.rfc-editor.org/rfc/rfc8446)) uses HMAC in two places:

**1. The key schedule (RFC 8446 §7.1).** Every secret in TLS 1.3 is derived with HKDF ([RFC 5869](https://www.rfc-editor.org/rfc/rfc5869)), and HKDF is HMAC:

```
HKDF-Extract(salt, IKM)   = HMAC-Hash(salt, IKM)
HKDF-Expand(PRK, info, L) = HMAC-Hash(PRK, info || 0x01) || ...

(EC)DHE shared secret
   └─ HKDF-Extract → Handshake Secret
        ├─ Derive-Secret → client/server handshake traffic secrets
        └─ HKDF-Extract → Master Secret
             └─ Derive-Secret → client/server application traffic secrets
                  └─ HKDF-Expand-Label → AEAD key + IV for records
```

The hash is the one named in the cipher suite: SHA-256 for `TLS_AES_128_GCM_SHA256`, SHA-384 for `TLS_AES_256_GCM_SHA384`.

**2. The Finished message (RFC 8446 §4.4.4).** Each side proves it saw the same handshake by sending:

```
finished_key = HKDF-Expand-Label(base_key, "finished", "", Hash.length)
verify_data  = HMAC(finished_key, Transcript-Hash(all handshake messages so far))
```

If an attacker altered any handshake message (for example, to downgrade the cipher suite or swap a key share), the transcripts differ, the HMACs differ, and the handshake fails.

### What Protects Each Record: the AEAD Tag

After the handshake, every TLS 1.3 record is encrypted **and** authenticated by the AEAD cipher in one operation:

```
TLS 1.3 Record:
┌──────────────────────────────┐
│ Header (5 bytes)             │ ← used as associated data
├──────────────────────────────┤
│ AEAD ciphertext:             │
│  ├─ Encrypted plaintext      │
│  ├─ Encrypted content type   │
│  └─ (optional padding)       │
├──────────────────────────────┤
│ AEAD tag (16 bytes)          │ ← GHASH (AES-GCM) or Poly1305,
│                              │   keyed by the HKDF-derived key
└──────────────────────────────┘
```

The sender's Envoy encrypts the record with the application traffic key and a per-record nonce, producing ciphertext plus tag. The receiver decrypts and checks the tag in the same step. If the tag doesn't match, the record is discarded and the connection is torn down. No HMAC is computed per record.

> **Historical note: TLS 1.2 CBC suites.** Older cipher suites such as `AES256-SHA` did use a per-record HMAC in a *MAC-then-encrypt* layout: compute `HMAC(mac_key, seq_num || header || plaintext)`, append it, pad, then encrypt with AES-CBC. That design enabled padding-oracle and timing attacks such as Lucky 13, one of the reasons TLS 1.3 allows only AEAD ciphers. Istio's mesh mTLS does not negotiate these suites by default.

### Where the Certificates Come From

The certificates used in the handshake are issued by Istio itself:

```
1. istiod acts as the mesh CA: either with a self-signed root it
   generates, or with a CA you plug in through the `cacerts` secret
2. istio-agent (in each sidecar) or ztunnel generates a private key
   and sends a CSR to istiod
3. istiod verifies the workload's identity and signs a short-lived
   certificate (24 hours by default)
4. istio-agent hands the certificate to Envoy over SDS, and rotates
   it automatically before it expires
```

cert-manager is only involved if you choose it: for example with [istio-csr](https://cert-manager.io/docs/usage/istio-csr/) to have cert-manager sign workload certificates, or to mint the intermediate CA you plug into `cacerts`.

---

## Real-World Scenario: Tampering Prevention in Istio

Let's trace through a concrete example of how the record protection stops tampering.

### Normal Request (Unmodified)

```
Frontend app → frontend sidecar
    ↓
[TLS 1.3 record: AEAD ciphertext + tag]
(contains GET /api/users/123, Authorization: Bearer token123)
    ↓
Backend sidecar decrypts and verifies the AEAD tag
    ✓ Tag valid
    ✓ Plaintext request passed to the backend app
```

### Attack Scenario: On-Path Attacker

An attacker sitting on the network between the two sidecars sees only ciphertext. They can't read `GET /api/users/123`, so they can't "rewrite it to `/api/admin/secrets`" either. The most they can do is flip bits in the ciphertext and hope:

```
Frontend sidecar sends:
[TLS record: ciphertext C, tag T]
    ↓
Attacker flips bits in C → C'
    ↓
[TLS record: ciphertext C', tag T]
    ↓
Backend sidecar:
1. AEAD-decrypt(key, nonce, header, C', T)
2. Tag check fails (T was computed over C, not C')
3. BoringSSL sends a bad_record_mac alert and closes the connection
```

What you actually observe is not a "security alert" but a broken connection: the client sees a reset or a 503, and the server sidecar's TLS error counters go up (Envoy's per-listener `ssl.connection_error` stat). With the transport failure reason in the access log (`%DOWNSTREAM_TRANSPORT_FAILURE_REASON%`) you can see why.

The attacker cannot produce a valid tag because they don't have the traffic keys, and those keys were derived (via HMAC-based HKDF) from a handshake whose integrity was confirmed by the HMAC in the Finished message.

**Out of scope: a compromised endpoint.** If the attacker controls one of the sidecars, or the pod it runs in, they hold the session keys and see plaintext. No MAC or AEAD protects against that. That threat is handled by workload isolation, short certificate lifetimes, and authorization policy, not by record protection.

### Why This Works, and When It Doesn't

1. **Keys come from an authenticated handshake**: Both sides prove identity with certificates, and the HMAC in each Finished message confirms that neither side's view of the handshake was altered
2. **The AEAD tag covers every record**: Changing even one bit of ciphertext or header makes the tag check fail
3. **Verification is automatic**: The proxy drops the connection on a bad tag
4. **Only where mTLS is actually used**: This protection applies only to connections that are really mTLS. Istio's default `PeerAuthentication` mode is `PERMISSIVE`, which also accepts plaintext. Ports excluded from traffic capture, and workloads without a sidecar or ambient enrollment, get no protection at all.

To make mTLS mandatory, set `STRICT` mode, mesh-wide in the root namespace or per namespace:

```yaml
apiVersion: security.istio.io/v1
kind: PeerAuthentication
metadata:
  name: default
  namespace: istio-system   # root namespace = mesh-wide
spec:
  mtls:
    mode: STRICT
```

---

## Key Takeaways

- **HMAC is a fingerprint**: It proves a message came from a known party and wasn't modified
- **Two hash operations**: Using ipad and opad padding prevents length-extension attacks and underpins HMAC's security proof
- **Symmetric key required**: Both sender and receiver must share the same secret key
- **One-way verification**: You can verify HMAC but can't forge it without the key
- **Istio's mTLS uses HMAC in the handshake**: TLS 1.3 derives every key with HKDF (HMAC) and authenticates the handshake with an HMAC in the Finished message
- **Records are protected by an AEAD**: AES-GCM or ChaCha20-Poly1305 tags, not a per-record HMAC, detect tampering on every record
- **Enforcement depends on STRICT mTLS**: In `PERMISSIVE` mode, or for traffic that bypasses the proxy, nothing is authenticated

In **Part 2/2** of this series, we'll explore advanced HMAC scenarios in Istio:
- Which cipher suites Istio negotiates, and where HMAC does and doesn't appear in each
- Debugging TLS handshake and certificate failures in Istio
- What actually drives the cost of mTLS
- Certificate rotation and session resumption

---

*Related posts:*
- *[Using Custom JWT Claims for Authorization in Istio Gateway](/blog/custom-claims-authorization-istio/)*
- *[Istio Observability: Golden Signals for Security Policies](/blog/istio-observability-control-plane/)*
- *[Building a Custom ext_authz Server for Istio](/blog/istio-ext-authz-guide/)*

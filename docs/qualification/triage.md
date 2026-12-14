<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Triaging a failed hardware run

The first question on a red Forge lane is not "what broke" but **"is this our
defect or the site's?"** Of the first three real runs, two failed on
infrastructure and one on a code defect, and each took hours to tell apart.
This is how to do it faster.

[hardware-qualification.md](hardware-qualification.md) says how to run the lane, and
[hardware-qualification-design.md](hardware-qualification-design.md) what it does. This
describes what to do when it stops doing it.

## Start with the artifacts

The upload runs whether the lane passed or failed (`if: always()`), and carries
whichever of these the run produced:

| Artifact | What it tells you |
|---|---|
| `qualify-e2e.log` | The Ginkgo run. Start here. |
| `qualify-e2e.junit.xml` | The same result, machine-readable. |
| `run-inputs.txt` | Which versions, images and settings the run actually resolved — including which were overridden. Answers "was it even testing what I thought?" |
| `nvkectl-diagnostics.tar.gz` | What `nvkectl` collected **on the node**. Present only when nvkectl wrote a diagnostics directory, which it does when it fails. |
| `site-cluster-state.txt` | The controller namespace and every pod, read with kubectl on the node. Present after any failure past the bootstrap. |
| `site-bundle.tar.gz`, `site-bundle-final.tar.gz` | The failure bundle: the node's state and logs (`node/`), the cluster's objects, events and pod logs across every namespace (`cluster/`), and a timeline sampled every 15 s from the bootstrap on (`timeline/`). `index.tsv` lists every section with its exit status (124 is the section's timeout, 127 a tool the node lacks, 141 output cut by the byte cap); `manifest.txt` says whether the collection finished. The first is taken at the spec that failed, the second from the teardown when a later spec failed too. |
| `site-bundle*.collection-failed.txt`, `site-bundle*.redaction-failed.txt` | In a bundle's place: why there is none. The second means the suite found something shaped like a credential after redaction and kept the archive back. |
| `kaps-bench-results.tar.gz` | kaps-bench's output dir from every recipe it ran: one folder per run with its preflight, metadata and measurements, published or not. Absent when no recipe got far enough for kaps-bench to write one. |
| `kaps-insight/<run id>/summary.md`, `junit.xml` | Advice that never fails the stream: kaps-insight's key performance indicator (KPI) verdict on each run in `kaps-bench-results.tar.gz`, with a hypothesis about a failed check's cause when a model key is set. If the "Review the kaps-bench runs" step ran and a run has no review, that step's log says why. |
| `tenant-diagnostics.json` | The tenant cluster's nodes as the controller API reports them, when a tenant failed to provision or to become Ready. |
| `tbot.log` | The Teleport bot. Only interesting when nothing could be reached at all. |

**An absent `nvkectl-diagnostics.tar.gz` is normal and is information.** `nvkectl`
writes its diagnostics directory when it fails, so no tarball usually means
bootstrap succeeded and the run failed somewhere after it. The suite
distinguishes this case (`ErrNoDiagnostics`) from a real failure to archive,
because reporting "could not collect diagnostics" for the ordinary case sends
the reader hunting a second fault that does not exist.

## Which step failed

Work down. Each step has a different owner.

```mermaid
flowchart TB
    R{"a red run"} --> A{"did the run reach Forge at all?"}

    A -->|"no: it failed in a step before the lane"| NEVER["setup, build, configuration<br/>or credentials, ours:<br/>read the failed step"]
    A -->|yes| B{"how far did it get?"}

    B -->|"the instance never became usable"| P{"which way?"}
    B -->|"the node came up, the cluster did not"| BOOT["bootstrap, ours<br/>read the nvkectl diagnostics tarball"]
    B -->|"the cluster exists and<br/>something cannot reach it"| TEN["tenant: usually the relay,<br/>or the missing control-plane VIP"]

    P -->|"no machine was ever offered"| CAP["capacity: unschedulable,<br/>not a defect"]
    P -->|"never got an address"| DHCP["the DHCP fault"]
    P -->|"Ready, but cloud-init never finished"| META["cloud-init: read its status and log;<br/>usually the metadata endpoint,<br/>broken by design right now"]
```

Only the bootstrap and tenant branches are usually ours, which is why naming
the step matters more than the stack trace.

### The run never reached the hardware

Symptoms: failure before any instance id appears in the log; `tbot.log`
carries the detail.

Almost always the Teleport join or the bot certificate, not Forge. The runner
joins with the repository's GitHub OIDC token and nothing is stored, so a
failure here is a trust-relationship problem rather than a credential that
expired.

### Provisioning: the instance never became usable

The provider waits twice, and the two waits fail differently.

**`not ready after 30m`** — Forge never brought the instance up, or brought it
up without an address. Ours to report, not to fix.

**`not reachable through <jump host> after 20m`** — Forge says Ready but sshd
never answered. This is the interesting one, because "Ready" means Forge handed
the machine over, not that the image was written and booted. The gap covers
the entire iPXE boot, disk write and first boot.

**cloud-init did not finish cleanly** — the node booted and answered, but
`cloud-init status --wait` returned non-zero. The log carries its output. Node
preflight rejects any cloud-init status other than `done`, so the run stops
here deliberately rather than failing later and less clearly.

### The DHCP fault, and how to recognise it

Seen on run 36066151933, tenant control-plane node `cp-4342`, stuck
`Configuring` for over 70 minutes. The signature, from the Serial-over-LAN
console:

- the interface is **up with carrier** — 200Gbps, LLDP peer visible — and has
  **no IP address**;
- `systemd-networkd` logged `Configuring with ...` and then nothing at all;
- `systemd-networkd-wait-online` failed;
- cloud-init could not reach `169.254.169.254` ("Network is unreachable"), fell
  back to `DataSourceNone`, and so set no hostname and installed no packages;
- `kubelet`, `containerd` and `nvke-agent` are all `inactive`, and the disk is
  nearly empty.

Carrier up and no address is the tell. That is DHCP, which is the site's, and
no amount of retrying from our side fixes it. File it against Forge with three
things, all of which the diagnostics bundle already contains: the instance id,
the MAC of the interface that got no lease, and the switch its LLDP peer names.
The switch matters most — it is what tells the site which DHCP scope to look
at, and it is the one field an operator cannot reconstruct after the instance
is gone.

Reaching the console at all goes through the site's SSH key group, which
governs Serial-over-LAN and not `authorized_keys`. It gives you a console on a
node you cannot ssh to, which is exactly the case that matters here.

### The metadata endpoint, which is broken by design right now

Since 2026-09-19 new instances cannot reach `169.254.169.254`. The lane works
around it with `phoneHomeEnabled=false`, because phone-home is what normally
flips an instance to Ready and the callback can never complete.

Two consequences when reading a failure:

- An instance that sits in `Provisioning` forever, on a path where we did *not*
  set the flag, is this fault and not a new one.
- Because the flag is off, **Ready no longer implies cloud-init finished**.
  That is why the provider separately waits on `cloud-init status --wait`, and
  why a node can be Ready and useless at the same time.

### Bootstrap: the node came up, the cluster did not

`nvkectl-diagnostics.tar.gz` exists. Read it first — it is nvkectl's own account of
what it was doing.

The two failure modes worth knowing in advance:

- **An opaque TLS handshake error on every dial.** The node agent's
  `AGENT_ARGS` and `nvkectl bootstrap site` disagree about mTLS. They have to
  match: `--disable-mtls` on one requires it on the other.
- **The cluster sits in Provisioning until the timeout, reporting nothing.**
  On the default agent args the agent expects a SPIFFE identity, which it can
  only get if the site spec carries the node's TPM EK thumbprint. Without one,
  nvkectl deploys no TPM attestor and the agent never attests.

### Tenant: the cluster was created and something could not reach it

If a tenant spec fails on a dial or a timeout rather than an assertion, check
whether the endpoint relay engaged. A working run logs it:

```
relaying the tenant API server  published="10.91.194.69:6443"  local="127.0.0.1:45011"
```

No such line, plus a timeout dialling a `10.x` address, means the relay did not
run and the runner tried to route to an address only the site can reach. That
was run 36051890151.

## Slow is not the same as hung

Two places where a healthy run looks stuck:

**Delete takes 20 to 40 minutes.** Forge does not release a machine promptly,
and a tenant cluster is not gone until both of its machines are. The measured
figure on the green run was 40.5 minutes against a 45-minute budget. Instances
reporting `Terminating` are making progress. Run 36051890151 failed its delete
at exactly 1800.306s against a 30-minute budget that was simply too small.

**Provisioning takes most of an hour before anything interesting happens.** The
green run took 81 minutes end to end. A lane that has been running 20 minutes
with a quiet log has not failed.

## Capacity

A `full` run needs three `cpu.himem.t1` machines: one site node, one tenant
control plane, one tenant worker. The site's pool of that type is small enough
that two concurrent runs contend for it. A create that fails immediately with a
capacity error, rather than timing out, means the slots are taken — often by
instances from an earlier run that are still `Terminating`.

Check before assuming a defect:

```
GET /v2/org/<org id>/forge/instance?siteId=<site id>
```

It returns a bare JSON list, not an object with an `instances` key.

## Before filing against Forge

Have these ready, all of which the artifacts carry:

- the instance id, and the run id;
- which of the two waits failed, and after how long;
- what the console showed, if it was reachable — carrier, address, and whether
  `systemd-networkd` said anything after `Configuring`;
- whether cloud-init reached the metadata endpoint.

A report naming the instance, the MAC and the switch is actionable. "The node
did not come up" is not.

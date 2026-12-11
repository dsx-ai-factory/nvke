# CP-50 PoC round 3 test results

- **Run date** December 10, 2026
- **Environment** Three fresh Ubuntu 24.04 VMs on nico-sim/libvirt with QEMU software emulation and Kubernetes 1.36.3.
- **Agent** The round 3 integration in this branch, based on the CP-50 spike at `eca1e41b0` and the CP-48 relay at `f7707f906`.
- **Result** All 10 checks passed. The validation runner exited with status 0.

The spike driver exercised the actual CP-48 `BeginSharedMaterialReceive`, `ExportSharedMaterial`, and `InstallSharedMaterial` RPCs. All requests used the same non-nil cluster UUID, and the agent recorded it in `/var/lib/nvke/pki-cluster-id`.

| Test case | Observed result | Status |
| --- | --- | --- |
| Verify three fresh guests | Each guest ran Kubernetes 1.36.3, exposed the bootstrap and relay RPCs, and had no cluster ID file or pre-staged CA certificate or service-account public key. | Pass |
| Init with existing PKI and no recorded cluster ID | Init returned `FailedPrecondition` before staging bootstrap files or writing a cluster ID. The existing CA fixture was unchanged. | Pass |
| Fresh Init and same-operation polling | Init created the shared PKI and recorded the UUID. Repeating the same Init request returned the same etcd member ID and left the PKI unchanged. | Pass |
| Init for another cluster and Join before relay | Init rejected a different UUID even when the caller reused the operation ID. Join without PKI returned `FailedPrecondition` and left etcd membership unchanged. | Pass |
| Export immediately after Init | Export rejected a different UUID. Export for the matching UUID succeeded and Install recorded it on the joiner. The seed agent's process ID stayed the same from Init through Export. | Pass |
| Relay and join both additional hosts | Both joiners received the shared PKI through CP-48, recorded the UUID, and completed Join. | Pass |
| Check etcd and replay Join | All three etcd voters were healthy. Replaying the completed Join returned the same member ID and left membership unchanged. | Pass |
| Check API readiness and PKI | Each API server returned `ok` on `/readyz`. The cluster, front-proxy, and etcd CA fingerprints and the service-account public key matched across all three hosts. | Pass |
| Reset the seed | Reset removed the recorded UUID and the seed's CA certificate. The same agent process refused Export for the old UUID. | Pass |
| Reuse the seed | The reset seed initialized under a new UUID with fresh PKI. | Pass |

The run covered agent-level integration with the spike driver in the local plaintext gRPC test configuration. CP-49 controller orchestration, external PKI, and other Kubernetes minors remain outside this run.

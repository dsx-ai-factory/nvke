# CAPD reboot controller (dev)

Small **dev-only** controller that reconciles CAPD `DockerMachine` objects and watches their owner CAPI `Machine` objects. It does two jobs an infrastructure provider does on a site:

- **Reboot.** When it sees a new reboot request on the `Machine` (`nvke.nvidia.com/reboot`, or the legacy `nke.nvidia.com/reboot`), it simulates a reboot by waiting for a configured duration and then signals completion to CWE via the `nvke.nvidia.com/reboot-complete-timestamp` annotation on that same CAPI `Machine`.
- **TPM identity.** When the `Machine` attests by TPM (`nvke.nvidia.com/spire-attestation-method: tpm`), it reads the EK certificate swtpm wrote at `/var/lib/swtpm/ek.cert` in the node container and sets `nvke.nvidia.com/spire-agent-spiffe-id-path: /spire/agent/tpm/<EK hash>`. The controller builds its ClusterStaticEntry and the SPIRE server's `tpm-pubhashes` allowlist from that annotation, as it does from CAPNICo's `status.tpmEkPubHash` on a site. Without it the SPIRE server falls back to verifying the EK certificate chain and refuses the node with `could not verify cert: x509: unhandled critical extension`.

## Enable in Tilt

This provider now loads by default as a path-based provider from `./hack/capd-reboot-controller`.

If you override `providers` in `tilt_config.json`, include the provider entry explicitly to keep it enabled:

```json
{
  "providers": [
    "capi_core",
    "bgp-containers",
    "capd",
    {
      "capd-reboot-controller": "./hack/capd-reboot-controller"
    }
  ]
}
```

The provider deploys the dev controller and makes CWE wait for it before becoming ready.

## Prerequisites

- `kubectl` with a kubeconfig for the **management** cluster (where CAPD runs).
- For the TPM identity: the host Docker socket at `/var/run/docker.sock`. The deployment mounts it from the kind node, which mounts it for CAPD.

## Configure the reboot delay

Tilt declaratively manages the `capd-reboot-controller-config` `ConfigMap`. By default it sets `CAPD_REBOOT_CONTROLLER_SLEEP_DURATION=10s`.

Configure this in the main CWE repo root `tilt_config.json`, not in `hack/capd-reboot-controller/`.

To override it, set `capd_reboot_controller_sleep_duration` in `tilt_config.json`:

```json
{
  "capd_reboot_controller_sleep_duration": "30s"
}
```

When that value changes, Tilt updates the `ConfigMap`, but the running controller does not reload the value automatically. Re-deploy the `capd-reboot-controller` resource in Tilt, or restart the `capd-reboot-controller` Deployment, to pick up the new value.

## Run the controller

```bash
cd hack/capd-reboot-controller
go run ./cmd/capd-reboot-controller
```

Uses `KUBECONFIG` if set; otherwise `~/.kube/config`.

## Behavior

- Watches `DockerMachine` (`infrastructure.cluster.x-k8s.io/v1beta2`) in all namespaces.
- For each object, loads the owning CAPI **Machine**.
- If the owning `Machine` has `metadata.annotations["nvke.nvidia.com/reboot"]` (or the legacy `nke.nvidia.com/reboot`), waits for the configured sleep duration and then server-side applies `nvke.nvidia.com/reboot-complete-timestamp` to that `Machine`.
- If the completion annotation is already at or after the requested reboot timestamp, skips the duplicate reconcile for that reboot request.

This module is **not** part of the main CWE `go.mod`; it is a standalone helper under `hack/`.

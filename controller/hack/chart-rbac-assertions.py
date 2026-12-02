# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Assert that the rendered tenant ClusterRole grants required permissions."""

import argparse
import copy
import json
import subprocess
import sys

import yaml

# The ConfigMap carrying the tenant RBAC manifest. Its name is a chart value
# (rbacConfigMap.name), so this script sets it rather than reading whatever the
# default happens to be: these assertions are about the permissions the manifest
# grants, and moving the default must not break them. That the value drives the
# ConfigMap, its Role, that Role's resourceNames and the RoleBinding is
# chart-identity-assertions.py's check, not this one's.
RBAC_CONFIG_MAP = "nvke-rbac"


def granted(rule_set, api_group, resource, verb, resource_name=None):
    """Return whether a rule grants the requested permission."""
    for rule in rule_set:
        if api_group not in (rule.get("apiGroups") or []):
            continue
        if resource not in (rule.get("resources") or []):
            continue
        if verb not in (rule.get("verbs") or []):
            continue
        if resource_name is not None and resource_name not in (rule.get("resourceNames") or []):
            continue
        return True
    return False


def controller_subjects(rendered, tenant_rbac_name):
    """Return each tenant RBAC binding that names the controller, with its subjects."""
    for document in yaml.safe_load_all(rendered):
        if (
            document
            and document.get("kind") == "ConfigMap"
            and document.get("metadata", {}).get("name") == RBAC_CONFIG_MAP
        ):
            inner = yaml.safe_load_all(document["data"]["manifest.yaml"])
            return {
                (binding["kind"], binding["metadata"].get("namespace", "")): [
                    subject.get("name") for subject in binding.get("subjects") or []
                ]
                for binding in inner
                if binding
                and binding.get("kind") in ("ClusterRoleBinding", "RoleBinding")
                and binding["metadata"]["name"] == tenant_rbac_name
            }
    return {}


def provider_manager(rendered, name):
    """Return the ClusterRole rules and binding subjects of a provider manager, or None when absent."""
    for document in yaml.safe_load_all(rendered):
        if (
            document
            and document.get("kind") == "ConfigMap"
            and document.get("metadata", {}).get("name") == RBAC_CONFIG_MAP
        ):
            objects = {
                obj["kind"]: obj
                for obj in yaml.safe_load_all(document["data"]["manifest.yaml"])
                if obj and obj["metadata"]["name"] == name
            }
            if not objects:
                return None
            return (
                objects["ClusterRole"]["rules"],
                [subject["name"] for subject in objects["ClusterRoleBinding"]["subjects"]],
            )
    return None


def main():
    """Render the chart and validate the embedded tenant RBAC manifest."""
    parser = argparse.ArgumentParser()
    parser.add_argument("--chart", required=True)
    parser.add_argument(
        "--tenant-rbac-name",
        default="nvke:cwe",
        help="Value of nvkeOIDCAuth.tenantRbacName; the rendered ClusterRole/Role/Binding objects use this name.",
    )
    args = parser.parse_args()
    tenant_rbac_name = args.tenant_rbac_name

    base_command = [
        "helm",
        "template",
        "cwe",
        args.chart,
        "--set",
        "spiffe.trustDomain=example.test",
        "--set",
        "nvkeOIDCAuth.enabled=true",
        "--set",
        "tenantAccess.enabled=true",
        "--set",
        f"nvkeOIDCAuth.tenantRbacName={tenant_rbac_name}",
        "--set",
        f"rbacConfigMap.name={RBAC_CONFIG_MAP}",
    ]
    command = [
        *base_command,
        "--set",
        "controllers.bootstrap.enabled=true",
        "--set",
        "spiffe.capiManagerSubject=spiffe://exchange.example/capi-manager",
        "--set",
        "spiffe.capiKubeadmControlPlaneManagerSubject=spiffe://exchange.example/kcp-manager",
        "--set",
        "spiffe.capiKubeadmBootstrapManagerSubject=spiffe://exchange.example/kubeadm-bootstrap-manager",
        "--set",
        "spiffe.capdManagerSubject=spiffe://exchange.example/capd-manager",
    ]
    rendered = subprocess.run(command, check=False, capture_output=True, text=True)
    if rendered.returncode != 0:
        sys.stderr.write(rendered.stderr)
        return rendered.returncode

    # The RBAC sits inside a ConfigMap value, so it is parsed twice.
    documents = [document for document in yaml.safe_load_all(rendered.stdout) if document]
    config_maps = [
        document
        for document in documents
        if document.get("kind") == "ConfigMap"
        and document.get("metadata", {}).get("name") == RBAC_CONFIG_MAP
    ]
    if not config_maps:
        print(f"ERROR: no {RBAC_CONFIG_MAP} ConfigMap in the rendered chart", file=sys.stderr)
        return 1

    inner = list(yaml.safe_load_all(config_maps[0]["data"]["manifest.yaml"]))
    additional_rbac = [
        {
            "apiVersion": "rbac.authorization.k8s.io/v1",
            "kind": "ClusterRole",
            "metadata": {"name": "node-reader"},
            "rules": [{"apiGroups": [""], "resources": ["nodes"], "verbs": ["get", "list"]}],
        },
        {
            "apiVersion": "rbac.authorization.k8s.io/v1",
            "kind": "ClusterRoleBinding",
            "metadata": {"name": "node-reader"},
            "subjects": [{"kind": "User", "name": "spiffe://example.test/node-reader", "apiGroup": "rbac.authorization.k8s.io"}],
            "roleRef": {"kind": "ClusterRole", "name": "node-reader", "apiGroup": "rbac.authorization.k8s.io"},
        },
    ]
    scoped_rbac = []
    for namespace in ("tenant-a", "tenant-b"):
        for kind in ("Role", "RoleBinding"):
            obj = copy.deepcopy(next(document for document in inner if document["kind"] == kind))
            obj["metadata"]["namespace"] = namespace
            if kind == "RoleBinding":
                obj["metadata"]["annotations"] = {"nvke.nvidia.com/identity-source": "operator"}
            scoped_rbac.append(obj)
    for additional in ([], None, additional_rbac, scoped_rbac):
        result = subprocess.run(
            [*command, "--values", "-"],
            input=yaml.safe_dump({"tenantAccess": {"additionalRBAC": additional}}),
            check=False,
            capture_output=True,
            text=True,
        )
        if result.returncode != 0:
            sys.stderr.write(result.stderr)
            return result.returncode
        actual_documents = [document for document in yaml.safe_load_all(result.stdout) if document]
        actual_config_map = next(
            document for document in actual_documents
            if document.get("kind") == "ConfigMap" and document["metadata"]["name"] == RBAC_CONFIG_MAP
        )
        actual_rbac = list(yaml.safe_load_all(actual_config_map["data"]["manifest.yaml"]))
        if actual_rbac != inner + (additional or []):
            print("ERROR: additional tenant RBAC must append complete documents without changing existing RBAC", file=sys.stderr)
            return 1
        actual_config_map["data"]["manifest.yaml"] = config_maps[0]["data"]["manifest.yaml"]
        if actual_documents != documents:
            print(f"ERROR: additional tenant RBAC must only change the {RBAC_CONFIG_MAP} manifest", file=sys.stderr)
            return 1

    for override, expected in (
        ("spiffe.trustDomain=", "spiffe.trustDomain must be set when tenantAccess.additionalRBAC is non-empty"),
        ("tenantAccess.enabled=false", "tenantAccess.enabled must be true when tenantAccess.additionalRBAC is non-empty"),
    ):
        for additional in ([], None, additional_rbac):
            result = subprocess.run(
                [*command, "--set", "nvkeOIDCAuth.enabled=false", "--set", override, "--values", "-"],
                input=yaml.safe_dump({"tenantAccess": {"additionalRBAC": additional}}),
                check=False,
                capture_output=True,
                text=True,
            )
            if additional:
                if result.returncode == 0 or expected not in result.stderr:
                    print(f"ERROR: expected render rejection: {expected}\n{result.stderr}", file=sys.stderr)
                    return 1
            elif result.returncode != 0:
                print(f"ERROR: empty additional RBAC must allow {override}\n{result.stderr}", file=sys.stderr)
                return 1

    for api_version, kind, invalid_field in (
        ("v1", "Secret", "kind"),
        ("v1", "ConfigMap", "kind"),
        ("rbac.authorization.k8s.io/v1", None, "kind"),
        ("example.test/v1", "Role", "apiVersion"),
        ("rbac.authorization.k8s.io/v1beta1", "ClusterRole", "apiVersion"),
        (None, "RoleBinding", "apiVersion"),
    ):
        obj = {"metadata": {"name": "invalid-object", "namespace": "tenant-a"}}
        if api_version is not None:
            obj["apiVersion"] = api_version
        if kind is not None:
            obj["kind"] = kind
        if kind == "Secret":
            obj["stringData"] = {"marker": "not-a-credential"}
        result = subprocess.run(
            [*command, "--values", "-"],
            input=yaml.safe_dump({"tenantAccess": {"additionalRBAC": [obj]}}),
            check=False,
            capture_output=True,
            text=True,
        )
        expected = f"tenantAccess.additionalRBAC[0]: {invalid_field} must be"
        if result.returncode == 0 or expected not in result.stderr:
            print(f"ERROR: expected render rejection: {expected}\n{result.stderr}", file=sys.stderr)
            return 1

    invalid_cases = [[document] for document in inner]
    for obj in additional_rbac + scoped_rbac:
        invalid_cases.append([obj, obj])
    for document in inner + additional_rbac:
        if document["kind"] in ("ClusterRole", "ClusterRoleBinding"):
            obj = copy.deepcopy(document)
            obj["metadata"]["namespace"] = "invalid-for-cluster-scoped-rbac"
            invalid_cases.append([obj])
    for kind in ("Role", "RoleBinding"):
        for namespace in (None, ""):
            obj = copy.deepcopy(next(document for document in scoped_rbac if document["kind"] == kind))
            if namespace is None:
                obj["metadata"].pop("namespace")
            else:
                obj["metadata"]["namespace"] = namespace
            invalid_cases.append([obj])
    for additional in invalid_cases:
        result = subprocess.run(
            [*command, "--values", "-"],
            input=yaml.safe_dump({"tenantAccess": {"additionalRBAC": additional}}),
            check=False,
            capture_output=True,
            text=True,
        )
        obj = additional[-1]
        namespace = obj["metadata"].get("namespace", "") if obj["kind"] in ("Role", "RoleBinding") else ""
        identity = f"{obj['kind']}/{namespace}/{obj['metadata']['name']}"
        expected = f"tenantAccess.additionalRBAC[{len(additional) - 1}]: duplicate RBAC object {identity}"
        if obj["kind"] in ("ClusterRole", "ClusterRoleBinding") and obj["metadata"].get("namespace"):
            expected = f"tenantAccess.additionalRBAC[0]: {obj['kind']} must not set metadata.namespace"
        elif obj["kind"] in ("Role", "RoleBinding") and not obj["metadata"].get("namespace"):
            expected = f"tenantAccess.additionalRBAC[0]: {obj['kind']} must set metadata.namespace"
        if result.returncode == 0 or expected not in result.stderr:
            print(f"ERROR: expected render rejection: {expected}\n{result.stderr}", file=sys.stderr)
            return 1

    roles = {
        (document.get("kind"), document["metadata"].get("namespace", ""), document["metadata"]["name"]): document
        for document in inner
        if document and document.get("kind") in ("ClusterRole", "Role")
    }
    cluster_role = roles.get(("ClusterRole", "", tenant_rbac_name))
    if cluster_role is None:
        print(f"ERROR: no {tenant_rbac_name} ClusterRole in the {RBAC_CONFIG_MAP} manifest", file=sys.stderr)
        return 1

    bindings = {
        document["metadata"]["name"]: document
        for document in inner
        if document and document.get("kind") == "ClusterRoleBinding"
    }
    capi_binding = bindings.get("nvke:capi-cluster-admin")
    if capi_binding is None:
        print(
            f"ERROR: no nvke:capi-cluster-admin ClusterRoleBinding in the {RBAC_CONFIG_MAP} manifest",
            file=sys.stderr,
        )
        return 1

    capi_subjects = {
        subject.get("name") for subject in capi_binding.get("subjects") or []
    }
    expected_capi_subjects = {
        "spiffe://exchange.example/capi-manager",
        "spiffe://exchange.example/kcp-manager",
        "spiffe://exchange.example/kubeadm-bootstrap-manager",
        "spiffe://exchange.example/capd-manager",
    }
    if capi_subjects != expected_capi_subjects:
        print(
            "ERROR: nvke:capi-cluster-admin subjects do not match configured identities\n"
            f"  got:  {sorted(capi_subjects)}\n"
            f"  want: {sorted(expected_capi_subjects)}",
            file=sys.stderr,
        )
        return 1

    exchange_subjects = {
        "spiffe.capiManagerSubject": "spiffe://exchange.example/capi-manager",
        "spiffe.capiKubeadmControlPlaneManagerSubject": "spiffe://exchange.example/kcp-manager",
        "spiffe.capiKubeadmBootstrapManagerSubject": "spiffe://exchange.example/kubeadm-bootstrap-manager",
        "spiffe.capdManagerSubject": "spiffe://exchange.example/capd-manager",
    }
    for missing_name in exchange_subjects:
        missing_subject_command = [
            *base_command,
            "--set",
            "spiffe.jwtExchangeEndpoint=https://exchange.example/v1/exchange",
            "--set",
            "spiffe.controllerSubject=spiffe://exchange.example/controller",
        ]
        for name, value in exchange_subjects.items():
            if name != missing_name:
                missing_subject_command.extend(["--set", f"{name}={value}"])
        missing_subject = subprocess.run(
            missing_subject_command,
            check=False,
            capture_output=True,
            text=True,
        )
        expected_error = f"{missing_name} must be set"
        if missing_subject.returncode == 0 or expected_error not in missing_subject.stderr:
            print(
                f"ERROR: token exchange without {missing_name} must fail with: {expected_error}",
                file=sys.stderr,
            )
            return 1

    # spiffe.cweSubject is the older name for spiffe.controllerSubject. Either
    # one satisfies the exchange requirement, and the new one wins when both are set.
    exchange_settings = ["--set", "spiffe.jwtExchangeEndpoint=https://exchange.example/v1/exchange"]
    for name, value in exchange_subjects.items():
        exchange_settings.extend(["--set", f"{name}={value}"])
    exchange_command = [*base_command, *exchange_settings]
    controller_subject_cases = [
        ("neither key", [], None),
        ("only spiffe.cweSubject", ["spiffe.cweSubject=spiffe://exchange.example/old"], "spiffe://exchange.example/old"),
        ("only spiffe.controllerSubject", ["spiffe.controllerSubject=spiffe://exchange.example/new"], "spiffe://exchange.example/new"),
        (
            "an empty spiffe.controllerSubject",
            ["spiffe.controllerSubject=", "spiffe.cweSubject=spiffe://exchange.example/old"],
            "spiffe://exchange.example/old",
        ),
        (
            "both keys",
            ["spiffe.cweSubject=spiffe://exchange.example/old", "spiffe.controllerSubject=spiffe://exchange.example/new"],
            "spiffe://exchange.example/new",
        ),
    ]
    for case, settings, want in controller_subject_cases:
        case_command = list(exchange_command)
        for setting in settings:
            case_command.extend(["--set", setting])
        result = subprocess.run(case_command, check=False, capture_output=True, text=True)
        if want is None:
            expected_error = "spiffe.controllerSubject (or the older spiffe.cweSubject) must be set"
            if result.returncode == 0 or expected_error not in result.stderr:
                print(
                    f"ERROR: token exchange with {case} must fail with: {expected_error}",
                    file=sys.stderr,
                )
                return 1
            continue
        if result.returncode != 0:
            sys.stderr.write(result.stderr)
            return result.returncode
        got = controller_subjects(result.stdout, tenant_rbac_name)
        expected = {
            ("ClusterRoleBinding", ""): [want],
            ("RoleBinding", "kube-system"): [want],
            ("RoleBinding", "kube-node-lease"): [want],
        }
        if got != expected:
            print(
                f"ERROR: token exchange with {case}: {tenant_rbac_name} bindings are {got}, want {expected}",
                file=sys.stderr,
            )
            return 1

    # A site that moves its value from the old key to the new one must render
    # exactly what it rendered before.
    same_value_renders = [
        subprocess.run(
            [*exchange_command, "--set", f"{key}=spiffe://exchange.example/controller"],
            check=False,
            capture_output=True,
            text=True,
        )
        for key in ("spiffe.cweSubject", "spiffe.controllerSubject")
    ]
    for result in same_value_renders:
        if result.returncode != 0:
            sys.stderr.write(result.stderr)
            return result.returncode
    if same_value_renders[0].stdout != same_value_renders[1].stdout:
        print(
            "ERROR: the same subject set through spiffe.cweSubject and through "
            "spiffe.controllerSubject renders different charts",
            file=sys.stderr,
        )
        return 1

    # CAPLL reads and patches Nodes in the tenant cluster. Its binding follows
    # launchLayer in supportedInfraProviders. With token exchange it needs an
    # explicit subject, and without one the chart renders nothing rather than
    # failing: a site that already grants CAPLL through additionalRBAC must keep
    # rendering on upgrade.
    launch_layer = ["--set", "supportedInfraProviders=nico\\,launchLayer"]
    capll_rules = [{"apiGroups": [""], "resources": ["nodes"], "verbs": ["get", "list", "patch"]}]
    capll_default = (capll_rules, ["spiffe://example.test/nvke-service/capi-provider-launchlayer-controller-manager"])
    # The grant such a site already carries, under the name it uses.
    site_capll_rbac = [
        {
            "apiVersion": "rbac.authorization.k8s.io/v1",
            "kind": "ClusterRole",
            "metadata": {"name": "nvke:capll-nodes"},
            "rules": capll_rules,
        },
    ]
    capll_cases = [
        ("nico only", [], None),
        ("launchLayer", launch_layer, capll_default),
        (
            "launchLayer with additionalRBAC nvke:capll-nodes",
            [*launch_layer, "--set-json", f"tenantAccess.additionalRBAC={json.dumps(site_capll_rbac)}"],
            capll_default,
        ),
        ("launchLayer with token exchange and no subject", [*launch_layer, *exchange_settings], None),
        (
            "launchLayer with token exchange and a subject",
            [
                *launch_layer,
                *exchange_settings,
                "--set",
                "spiffe.capllManagerSubject=spiffe://exchange.example/capll-manager",
            ],
            (capll_rules, ["spiffe://exchange.example/capll-manager"]),
        ),
    ]
    for case, settings, want in capll_cases:
        result = subprocess.run(
            [*base_command, "--set", "spiffe.controllerSubject=spiffe://exchange.example/controller", *settings],
            check=False,
            capture_output=True,
            text=True,
        )
        if result.returncode != 0:
            sys.stderr.write(result.stderr)
            return result.returncode
        got = provider_manager(result.stdout, "nvke:capll-manager")
        if got != want:
            print(f"ERROR: {case}: nvke:capll-manager is {got}, want {want}", file=sys.stderr)
            return 1

    # The pod VM provider reads the Node of each Machine in the tenant cluster
    # and sets its providerID. Its binding follows capi.rbac.podvm, the value
    # that says the provider is installed, and the rules of CAPLL for token
    # exchange: an explicit subject, or nothing rendered.
    podvm_rbac = ["--set", "capi.rbac.create=true", "--set", "capi.rbac.podvm=true"]
    podvm_rules = [{"apiGroups": [""], "resources": ["nodes"], "verbs": ["get", "patch"]}]
    podvm_default = (podvm_rules, ["spiffe://example.test/nvke-service/podvm-controller-manager"])
    # The grant of a site that gave the provider its right before this binding.
    site_podvm_rbac = [
        {
            "apiVersion": "rbac.authorization.k8s.io/v1",
            "kind": "ClusterRole",
            "metadata": {"name": "nvke:podvm-nodes"},
            "rules": podvm_rules,
        },
    ]
    podvm_cases = [
        ("no pod VM provider", [], None),
        ("capi.rbac.podvm without capi.rbac.create", ["--set", "capi.rbac.podvm=true"], None),
        ("capi.rbac.podvm", podvm_rbac, podvm_default),
        (
            "capi.rbac.podvm with additionalRBAC nvke:podvm-nodes",
            [*podvm_rbac, "--set-json", f"tenantAccess.additionalRBAC={json.dumps(site_podvm_rbac)}"],
            podvm_default,
        ),
        ("capi.rbac.podvm with token exchange and no subject", [*podvm_rbac, *exchange_settings], None),
        (
            "capi.rbac.podvm with token exchange and a subject",
            [
                *podvm_rbac,
                *exchange_settings,
                "--set",
                "spiffe.podvmManagerSubject=spiffe://exchange.example/podvm-manager",
            ],
            (podvm_rules, ["spiffe://exchange.example/podvm-manager"]),
        ),
    ]
    for case, settings, want in podvm_cases:
        result = subprocess.run(
            [*base_command, "--set", "spiffe.controllerSubject=spiffe://exchange.example/controller", *settings],
            check=False,
            capture_output=True,
            text=True,
        )
        if result.returncode != 0:
            sys.stderr.write(result.stderr)
            return result.returncode
        got = provider_manager(result.stdout, "nvke:podvm-manager")
        if got != want:
            print(f"ERROR: {case}: nvke:podvm-manager is {got}, want {want}", file=sys.stderr)
            return 1

    # API group, resource, verb, optional resource name, and the caller that
    # breaks without it. Keep the signer permission restricted to
    # kubelet-serving rather than accepting approval of every signer.
    required = [
        ("", "nodes", "patch", None, "node updates"),
        ("", "nodes", "delete", None, "node teardown"),
        ("", "nodes/status", "patch", None, "ApplyNodeCondition"),
        ("", "pods/eviction", "create", None, "node drain"),
        ("", "namespaces", "get", "kube-system", "LabelSystemNamespacesForPSA"),
        ("", "namespaces", "patch", "kube-system", "LabelSystemNamespacesForPSA"),
        ("", "namespaces", "get", "tigera-operator", "LabelSystemNamespacesForPSA"),
        ("", "namespaces", "patch", "tigera-operator", "LabelSystemNamespacesForPSA"),
        ("", "namespaces", "get", "ovn-kubernetes", "LabelSystemNamespacesForPSA"),
        ("", "namespaces", "patch", "ovn-kubernetes", "LabelSystemNamespacesForPSA"),
        (
            "certificates.k8s.io",
            "certificatesigningrequests",
            "get",
            None,
            "CSR reconciliation",
        ),
        (
            "certificates.k8s.io",
            "certificatesigningrequests",
            "list",
            None,
            "CSR controller cache",
        ),
        (
            "certificates.k8s.io",
            "certificatesigningrequests",
            "watch",
            None,
            "CSR controller watch",
        ),
        (
            "certificates.k8s.io",
            "certificatesigningrequests/approval",
            "update",
            None,
            "CSR approval update",
        ),
        (
            "certificates.k8s.io",
            "signers",
            "approve",
            "kubernetes.io/kubelet-serving",
            "kubelet-serving approval",
        ),
        (
            "rbac.authorization.k8s.io",
            "clusterrolebindings",
            "create",
            None,
            "bootstrap ClusterRoleBinding creation",
        ),
        (
            "rbac.authorization.k8s.io",
            "clusterrolebindings",
            "get",
            "nvke-bootstrap-node-bootstrapper",
            "bootstrap ClusterRoleBinding reconciliation",
        ),
        (
            "rbac.authorization.k8s.io",
            "clusterrolebindings",
            "patch",
            "nvke-bootstrap-kubeadm-get-nodes",
            "bootstrap ClusterRoleBinding reconciliation",
        ),
        (
            "rbac.authorization.k8s.io",
            "clusterroles",
            "bind",
            "system:node-bootstrapper",
            "bootstrap ClusterRoleBinding creation",
        ),
        (
            "rbac.authorization.k8s.io",
            "clusterroles",
            "bind",
            "kubeadm:get-nodes",
            "bootstrap ClusterRoleBinding creation",
        ),
    ]
    missing = [
        f"{group or '<core>'}/{resource} ({verb}) - needed by {reason}"
        for group, resource, verb, resource_name, reason in required
        if not granted(
            cluster_role.get("rules") or [],
            group,
            resource,
            verb,
            resource_name,
        )
    ]
    if missing:
        for permission in missing:
            print(f"ERROR: {tenant_rbac_name} ClusterRole is missing {permission}", file=sys.stderr)
        return 1

    namespaced_required = {
        "kube-system": (
            (
                "rolebindings",
                ("create", None),
                ("get", "nvke-bootstrap-kubeadm-nodes-kubeadm-config"),
                ("patch", "nvke-bootstrap-kube-proxy"),
            ),
            (
                "roles",
                ("bind", "kubeadm:nodes-kubeadm-config"),
                ("bind", "kubeadm:kubelet-config"),
                ("bind", "kube-proxy"),
            ),
        ),
        "kube-public": (
            (
                "rolebindings",
                ("create", None),
                ("get", "nvke-bootstrap-kubeadm-bootstrap-signer-clusterinfo"),
                ("patch", "nvke-bootstrap-kubeadm-bootstrap-signer-clusterinfo"),
            ),
            (
                "roles",
                ("bind", "kubeadm:bootstrap-signer-clusterinfo"),
            ),
        ),
    }
    for namespace, resources in namespaced_required.items():
        role = roles.get(("Role", namespace, tenant_rbac_name))
        if role is None:
            print(f"ERROR: no {tenant_rbac_name} Role in namespace {namespace}", file=sys.stderr)
            return 1
        for resource in resources:
            for verb, resource_name in resource[1:]:
                if not granted(
                    role.get("rules") or [],
                    "rbac.authorization.k8s.io",
                    resource[0],
                    verb,
                    resource_name,
                ):
                    print(
                        f"ERROR: {tenant_rbac_name} Role in {namespace} is missing "
                        f"rbac.authorization.k8s.io/{resource[0]} ({verb}, {resource_name or '*'})",
                        file=sys.stderr,
                    )
                    return 1

    disabled_rendered = subprocess.run(base_command, check=False, capture_output=True, text=True)
    if disabled_rendered.returncode != 0:
        sys.stderr.write(disabled_rendered.stderr)
        return disabled_rendered.returncode
    disabled_documents = [document for document in yaml.safe_load_all(disabled_rendered.stdout) if document]
    disabled_config_map = next(
        document
        for document in disabled_documents
        if document.get("kind") == "ConfigMap" and document["metadata"]["name"] == RBAC_CONFIG_MAP
    )
    disabled_inner = [
        document for document in yaml.safe_load_all(disabled_config_map["data"]["manifest.yaml"]) if document
    ]
    disabled_roles = {
        (document.get("kind"), document["metadata"].get("namespace", ""), document["metadata"]["name"]): document
        for document in disabled_inner
        if document.get("kind") in ("ClusterRole", "Role")
    }
    bootstrap_permissions = {
        ("ClusterRole", ""): (
            ("clusterrolebindings", "create", None),
            ("clusterrolebindings", "get", "nvke-bootstrap-node-bootstrapper"),
            ("clusterrolebindings", "patch", "nvke-bootstrap-kubeadm-get-nodes"),
            ("clusterroles", "bind", "system:node-bootstrapper"),
            ("clusterroles", "bind", "kubeadm:get-nodes"),
        ),
        ("Role", "kube-system"): (
            ("rolebindings", "create", None),
            ("rolebindings", "get", "nvke-bootstrap-kubeadm-nodes-kubeadm-config"),
            ("rolebindings", "patch", "nvke-bootstrap-kube-proxy"),
            ("roles", "bind", "kubeadm:nodes-kubeadm-config"),
            ("roles", "bind", "kubeadm:kubelet-config"),
            ("roles", "bind", "kube-proxy"),
        ),
    }
    for (kind, namespace), permissions in bootstrap_permissions.items():
        role = disabled_roles.get((kind, namespace, tenant_rbac_name))
        if role is None:
            print(f"ERROR: no {tenant_rbac_name} {kind} in namespace {namespace}", file=sys.stderr)
            return 1
        for resource, verb, resource_name in permissions:
            if granted(
                role.get("rules") or [],
                "rbac.authorization.k8s.io",
                resource,
                verb,
                resource_name,
            ):
                print(
                    f"ERROR: {tenant_rbac_name} {kind} in {namespace or '<cluster>'} grants "
                    f"bootstrap permission {resource} ({verb}, {resource_name or '*'}) "
                    "when controllers.bootstrap.enabled=false",
                    file=sys.stderr,
                )
                return 1

    disabled_kube_public_objects = [
        document
        for document in disabled_inner
        if document.get("kind") in ("Role", "RoleBinding")
        and document["metadata"].get("namespace") == "kube-public"
        and document["metadata"]["name"] == tenant_rbac_name
    ]
    if disabled_kube_public_objects:
        print(
            f"ERROR: {tenant_rbac_name} kube-public Role and RoleBinding must not render "
            "when controllers.bootstrap.enabled=false",
            file=sys.stderr,
        )
        return 1

    # Adopt reads the cluster the controller runs on with the controller's own
    # service account, and only while clusterSelfAdoptionEnabled serves it.
    for enabled in (True, False):
        adoption = subprocess.run(
            [*base_command, "--set", f"clusterSelfAdoptionEnabled={str(enabled).lower()}"],
            check=False,
            capture_output=True,
            text=True,
        )
        if adoption.returncode != 0:
            sys.stderr.write(adoption.stderr)
            return adoption.returncode
        objects = {
            (document["kind"], document["metadata"].get("namespace", "")): document
            for document in yaml.safe_load_all(adoption.stdout)
            if document and document["metadata"]["name"].endswith("-adoption")
        }
        if not enabled:
            if objects:
                print(f"ERROR: adoption RBAC must not render when clusterSelfAdoptionEnabled=false: {sorted(objects)}", file=sys.stderr)
                return 1
            continue
        cluster_role = objects.get(("ClusterRole", ""))
        role = objects.get(("Role", "kube-system"))
        if not cluster_role or not granted(cluster_role["rules"], "", "nodes", "list"):
            print("ERROR: the adoption ClusterRole must grant list on nodes", file=sys.stderr)
            return 1
        if not role or not granted(role["rules"], "", "configmaps", "get", "kubeadm-config"):
            print("ERROR: the kube-system adoption Role must grant get on the kubeadm-config ConfigMap", file=sys.stderr)
            return 1
        for kind, namespace in (("ClusterRoleBinding", ""), ("RoleBinding", "kube-system")):
            binding = objects.get((kind, namespace))
            if not binding or [s.get("kind") for s in binding.get("subjects") or []] != ["ServiceAccount"]:
                print(f"ERROR: the adoption {kind} must bind the controller's ServiceAccount", file=sys.stderr)
                return 1

    print(f"{tenant_rbac_name} ClusterRole grants all {len(required)} required permissions")
    print("bootstrap tenant RBAC follows controllers.bootstrap.enabled")
    print("nvke:capi-cluster-admin uses all configured CAPI controller subjects")
    print("token exchange requires explicit subjects for every CAPI controller")
    print("nvke:capll-manager follows launchLayer and, with token exchange, spiffe.capllManagerSubject")
    print("nvke:podvm-manager follows capi.rbac.podvm and, with token exchange, spiffe.podvmManagerSubject")
    print(f"{tenant_rbac_name} bindings take spiffe.controllerSubject over spiffe.cweSubject, render the same for either, and need one with token exchange")
    print("adoption RBAC follows clusterSelfAdoptionEnabled and stays read-only")
    return 0


if __name__ == "__main__":
    sys.exit(main())

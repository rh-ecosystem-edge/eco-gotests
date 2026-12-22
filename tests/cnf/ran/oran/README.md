# O-RAN (O-Cloud Manager)

Black-box conformance suite for an already-installed O-Cloud Manager
([`oran-o2ims`](https://github.com/openshift-kni/oran-o2ims)) on an [ACM](https://docs.redhat.com/en/documentation/red_hat_advanced_cluster_management_for_kubernetes) hub. The suite installs nothing — it drives the
[O2IMS REST API](https://github.com/openshift-kni/oran-o2ims/blob/main/docs/user-guide/api-overview.md) and the Kubernetes CRs
that the operator manages, and verifies the operator behaves as expected.

## Overview

The suite covers the O-Cloud Manager surface end to end:

- [ClusterTemplate](https://github.com/openshift-kni/oran-o2ims/blob/main/docs/user-guide/template-overview.md) and ClusterInstance
  [provisioning](https://github.com/openshift-kni/oran-o2ims/blob/main/docs/user-guide/cluster-provisioning.md) (validation, fulfilment, updates,
  immutable fields).
- The [inventory API](https://github.com/openshift-kni/oran-o2ims/blob/main/docs/user-guide/inventory-api.md): O-Cloud, Locations, O-Cloud Sites, Resource
  Pools, Resources, Resource Types, Deployment Managers, alarm dictionaries.
- The [cluster API](https://github.com/openshift-kni/oran-o2ims/blob/main/docs/user-guide/cluster-api.md): NodeClusterTypes, NodeClusters, ClusterResources,
  subscriptions.
- The artifacts API: ManagedInfrastructureTemplates and their defaults.
- [Alarms](https://github.com/openshift-kni/oran-o2ims/blob/main/docs/user-guide/alarms-user-guide.md) and subscription notifications.
- Day-2 hardware workflows (BMC, BIOS, [firmware](https://github.com/openshift-kni/oran-o2ims/blob/main/docs/user-guide/firmware-update-workflow.md)) via
  [Metal3](https://metal3.io/).
- Security hardening (reserved namespaces, `o2ims-reader` RBAC).

The suite assumes the O-Cloud Manager stack is healthy and correctly configured; it does
not install ACM, MCE, GitOps, Metal3, or the operator itself.

## Prerequisites

On the hub (the ACM hub that owns the O-Cloud Manager; see the operator's
[prerequisites](https://github.com/openshift-kni/oran-o2ims/blob/main/docs/user-guide/prereqs.md)):

- [ACM](https://docs.redhat.com/en/documentation/red_hat_advanced_cluster_management_for_kubernetes)/[MCE](https://docs.redhat.com/en/documentation/red_hat_advanced_cluster_management_for_kubernetes/latest/html/clusters/cluster_mce_overview),
  [OpenShift GitOps](https://docs.redhat.com/en/documentation/red_hat_openshift_gitops),
  [SiteConfig/ClusterInstance](https://github.com/stolostron/siteconfig), and Metal3
  ([Bare Metal Operator](https://github.com/metal3-io/baremetal-operator)).
- The [O-Cloud Manager operator](https://github.com/openshift-kni/oran-o2ims) in the `oran-o2ims` namespace, with a reachable O2IMS
  route ([environment setup](https://github.com/openshift-kni/oran-o2ims/blob/main/docs/user-guide/environment-setup.md)).
- An identity the suite can authenticate with (OAuth client credentials, or a bearer token).
- The hardware inventory: `Location`, `OCloudSite`, `ResourcePool`, `BareMetalHost`, and
  `HardwareProfile` resources ([server onboarding](https://github.com/openshift-kni/oran-o2ims/blob/main/docs/user-guide/server-onboarding.md)).
- The ClusterTemplate family the suite uses, from `<ct-name>.<affix>-v1` through
  `<ct-name>.<affix>-v20`, in the namespace specified by the ProvisioningRequest's `spec.templateName` (see
  [Known limitations](#known-limitations-when-running-outside-the-vendor-lab)).
- For the alarms and notification specs: a mock SMO server (deployment `oran-smo-server`)
  in `ECO_CNF_RAN_MOCK_SMO_NAMESPACE`, exposed at
  `<ECO_CNF_RAN_MOCK_SMO_SUBDOMAIN>.<hub-apps-domain>`, and
  [registered in the inventory](https://github.com/openshift-kni/oran-o2ims/blob/main/docs/user-guide/environment-setup.md).
- A provisioned spoke that the hub manages (used by the `post-provision` and `metal3-day2`
  specs).

The suite only asserts that the hub is present in `BeforeSuite`. The spoke is required by
the provisioning and post-provision phases, and is provisioned by the `provision` phase.

## Inputs

Global inputs and the full list of O-RAN environment variables are documented in the parent
suite README, under
[O-RAN inputs](../README.md#o-ran-inputs). The values most important for a local run:

| Variable | Required | Purpose |
|----------|----------|---------|
| `ECO_CNF_RAN_KUBECONFIG_HUB` | Yes | Hub kubeconfig. The suite fails `BeforeSuite` without it. |
| `KUBECONFIG` | Yes | Spoke kubeconfig. Must be a **writable** file path — the `provision` phase overwrites it with the newly provisioned spoke's admin kubeconfig from hub secret `<spoke>-admin-kubeconfig`. |
| `ECO_CNF_RAN_SPOKE1_NAME` | Recommended | Spoke cluster name. If unset it is derived from the `KUBECONFIG` server as `api.<name>.…`. |
| `ECO_CNF_RAN_HUB_APPS_DOMAIN` | Yes | `apps.<hub-cluster>.<domain>`. O2IMS is reached at `o2ims.<domain>` and, in OAuth mode, [Keycloak](https://docs.redhat.com/en/documentation/red_hat_build_of_keycloak) at `keycloak.<domain>`. |
| `ECO_CNF_RAN_O2IMS_TOKEN` | Token mode | Bearer token for the O2IMS API. Used when OAuth client credentials are not set. |
| `ECO_CNF_RAN_O2IMS_OAUTH_CLIENT_ID` / `_SECRET` | OAuth mode | Client-credentials client for the O2IMS API. |
| `ECO_CNF_RAN_O2IMS_CLIENT_CERT_SECRET` / `_NAMESPACE` | OAuth mode | Secret with the mTLS client certificate (`tls.crt`, `tls.key`, optional `ca.crt`). |
| `ECO_CNF_RAN_CLUSTER_TEMPLATE_AFFIX` | Template specs | Affix in `<affix>-vN` versions and `<ct-name>.<affix>-vN` ClusterTemplate names. The namespace comes from `spec.templateName`. |
| `ECO_CNF_RAN_PROVISIONING_REQUEST_URL` / `_PATH` | Template specs | Site-config ProvisioningRequest YAML. The URL form must be `https`. |
| `ECO_CNF_RAN_MOCK_SMO_NAMESPACE` / `_SUBDOMAIN` | Alarms/notifications | Location of the externally deployed mock SMO. |

Notes:

- The suite uses **either** OAuth client credentials (with the client certificate for mTLS
  and certificate-bound tokens) **or** a bearer token. In token mode the O2IMS certificate is
  verified against the system roots and the hub's default router CA
  (`openshift-ingress/router-certs-default`), so a route serving another certificate
  fails with an x509 error instead of receiving the token.
- The `o2ims-reader` RBAC security test (89915) uses the OAuth reader scopes when OAuth
  client credentials are set. In token mode it creates a temporary service account bound to
  `oran-o2ims-reader-role`, mints a token for it, and removes both afterwards.

## Test phases and labels

Every spec carries the `cnf`, `ran`, and `oran` labels plus one or more of the labels below.
`ECO_TEST_LABELS` is passed to ginkgo's [`--label-filter`](https://onsi.github.io/ginkgo/#spec-labels), so any boolean
expression works.

| Label | File | What it does |
|-------|------|--------------|
| `pre-provision` | [`oran-pre-provision.go`](tests/oran-pre-provision.go) | ClusterTemplate validation and ProvisioningRequest rejection paths (runs before any cluster is provisioned). |
| `pre-provision`, `security` | [`oran-security.go`](tests/oran-security.go) | Reserved/invalid `clusterName` rejection, `o2ims-reader` RBAC. |
| `pre-provision`, `template-inventory` | [`oran-template-inventory.go`](tests/oran-template-inventory.go) | Artifacts API listing, filtering, and defaults for ManagedInfrastructureTemplates. |
| `provision` | [`oran-provision.go`](tests/oran-provision.go) | Creates the primary ProvisioningRequest and verifies the spoke is provisioned. Ordered, `ContinueOnFailure`. |
| `post-provision` | [`oran-post-provision.go`](tests/oran-post-provision.go) | Updates to the fulfilled ProvisioningRequest (labels, policy parameters, template versions, immutable fields). |
| `post-provision`, `alarms` | [`oran-alarms-v1.go`](tests/oran-alarms-v1.go), [`oran-alarms-v2.go`](tests/oran-alarms-v2.go) | Alarm read-back and notification delivery via [Alertmanager](https://prometheus.io/docs/alerting/latest/alertmanager/) and the mock SMO. Version-dependent; see [Alarm test versions](#alarm-test-versions). |
| `post-provision`, `inventory` | [`oran-inventory.go`](tests/oran-inventory.go) | Inventory API conformance. |
| `post-provision`, `cluster-api` | [`oran-clusters.go`](tests/oran-clusters.go) | Cluster API conformance. |
| `metal3-day2` | [`oran-day2-metal3.go`](tests/oran-day2-metal3.go) | Day-2 BMC/BIOS/firmware workflows. Run after `post-provision`. |

Intended execution order:

```
pre-provision (incl. security, template-inventory)
  -> provision
  -> post-provision (incl. alarms, inventory, cluster-api)
  -> metal3-day2
```

The specs in [`oran-post-provision.go`](tests/oran-post-provision.go) and
[`oran-day2-metal3.go`](tests/oran-day2-metal3.go) pull the primary ProvisioningRequest
created by `provision` and require it to be `Fulfilled`, so they cannot run before
`provision` on a fresh environment. The `alarms`, `inventory`, and `cluster-api` specs also
carry the `post-provision` label but do not use that request; they run against any hub with
a managed spoke.

### Alarm test versions

The Infrastructure Monitoring API changed in O-Cloud Manager 5.1, so the `alarms` specs
live in two mutually exclusive suites:

- [`oran-alarms-v1.go`](tests/oran-alarms-v1.go) runs when the O-Cloud Manager CSV in the
  `oran-o2ims` namespace is earlier than `5.1.0-0`.
- [`oran-alarms-v2.go`](tests/oran-alarms-v2.go) runs when that CSV is `5.1.0-0` or later.

Both suites carry the `alarms` label. Each checks the hub's O-Cloud Manager version in
`BeforeEach` and skips when it does not match, so selecting `alarms` runs the suite that
matches the hub. [`oran-alarms.go`](tests/oran-alarms.go) holds the helpers shared by both.

## Running the suite

From the repository root, using the [test runner](../../../../scripts/test-runner.sh)
(`make run-tests` in the [Makefile](../../../../Makefile)):

```bash
export KUBECONFIG=<path-to-spoke-kubeconfig>
export ECO_CNF_RAN_KUBECONFIG_HUB=<path-to-hub-kubeconfig>
export ECO_CNF_RAN_HUB_APPS_DOMAIN=apps.<hub-cluster>.<domain>

# token mode (labs without Keycloak), or use the OAuth variables instead
export ECO_CNF_RAN_O2IMS_TOKEN=<token>

# template specs (most of pre-provision): see Inputs
export ECO_CNF_RAN_CLUSTER_TEMPLATE_AFFIX=<affix>
export ECO_CNF_RAN_PROVISIONING_REQUEST_PATH=<provisioning-request-yaml>

export ECO_TEST_FEATURES=oran
export ECO_TEST_LABELS="oran && pre-provision"
make run-tests
```

Useful variants:

```bash
# The inventory specs. Not read-only: they create and delete subscriptions,
# Locations and ResourcePools, and the notification specs need the mock SMO.
ECO_TEST_LABELS="oran && inventory" make run-tests

# Only the inventory specs that issue GET requests
ECO_TEST_LABELS="oran && inventory" ./scripts/test-runner.sh \
  --focus='retrieves|returns 404|rejects invalid filter|rejects unauthenticated|field selection'

# Direct ginkgo invocation for a single package
ginkgo --timeout=2h --label-filter="oran && cluster-api" ./tests/cnf/ran/oran/...
```

With the test runner, `ECO_TEST_TIMEOUT` sets the
[ginkgo timeout](https://onsi.github.io/ginkgo/#interrupting-aborting-and-timing-out-suites) (default `24h`). Direct
ginkgo runs do not read it and default to `1h`; pass `--timeout` instead. `--focus` is
ginkgo's [description-based filtering](https://onsi.github.io/ginkgo/#description-based-filtering). Reports are written to
`ECO_REPORTS_DUMP_DIR` (default `/tmp/reports`). `ECO_ENABLE_REPORT=false` disables only the
`report_testrun.xml` test-run report; the suite's JUnit report is always written.

## Running locally against a lab

QE CI sets the hub up with the eco-ci-cd playbook
[`playbooks/ran/hub-sno-oran-setup.yml`](https://github.com/openshift-kni/eco-ci-cd/blob/main/playbooks/ran/hub-sno-oran-setup.yml),
which wraps the
[`oran_setup_mtls_oauth`](https://github.com/openshift-kni/eco-ci-cd/tree/main/playbooks/roles/oran_setup_mtls_oauth)
role.
A lab hub that was set up some other way usually lacks a few things the suite needs. The
[`ocloud` CLI](https://github.com/sebrandon1/ocloud-cli) adds them, checks the hub, and
writes the suite's inputs. The `qe` commands are newer than the latest `ocloud` release, so
install from `main` until a release includes them:

```bash
go install github.com/sebrandon1/ocloud-cli/cmd/ocloud@main

export KUBECONFIG=<hub-kubeconfig>   # for ocloud; oran.env sets the suite's own

ocloud qe init --wait                # set the hub up for the suite
ocloud qe precheck                   # OK/WARN/FAIL per prerequisite, naming the specs it breaks
ocloud qe env --dir ~/.config/ocloud/qe

source ~/.config/ocloud/qe/oran.env
ECO_TEST_LABELS="oran && (inventory || cluster-api || template-inventory || alarms || security)" \
  make run-tests
```

What [`ocloud qe init`](https://github.com/sebrandon1/ocloud-cli/blob/main/docs/commands.md#qe)
sets up, and the specs that fail without it:

| Hub change | Specs that need it |
|------------|--------------------|
| Inventory `spec.cloudID`. Without it, `globalCloudId` is the nil UUID. | 89890 |
| A `<template-name>.<affix>-v1` ClusterTemplate, copied from the newest template of the family | 82941, 82942 |
| A mock SMO (`oran-smo-server`, without OAuth) and the Inventory SMO registration. Without a registered SMO, O2IMS rejects every subscription callback with `400 callback URL validation failed`. | 89880-89883, 89886, 89900, 89901, `alarms` |

It only creates what is missing, and leaves alone an SMO, CA bundle, or
[Argo CD](https://argo-cd.readthedocs.io/en/stable/)-managed
template that someone else configured. `ocloud qe teardown` removes the mock SMO and its
registration again.

> **Warning:** `ocloud qe teardown` deletes the whole `oran-smo` namespace (or
> `--smo-namespace`) and the `oran-smo-*` cluster roles and bindings. It does not check who
> created them, even when `qe init` left an existing `oran-smo-server` in place. After
> `source oran.env`, `KUBECONFIG` points at the spoke, so pass the hub kubeconfig. Run
> `ocloud --kubeconfig <hub-kubeconfig> qe teardown --dry-run` first, and do not run it when
> the namespace holds an SMO or other resources you did not create with `qe init`.

`ocloud qe env --dir <dir>` writes three files:

- the spoke's admin kubeconfig, read from the hub (`KUBECONFIG`)
- the spoke's ProvisioningRequest, reduced to its name and spec
  (`ECO_CNF_RAN_PROVISIONING_REQUEST_PATH`)
- `oran.env`, with every export the suite reads

`oran.env` mints the O2IMS token with `ocloud qe token` each time it is sourced, so no
token is stored on disk.

These steps cover token mode. OAuth mode (Keycloak, client certificates) still needs the
[eco-ci-cd setup](https://github.com/openshift-kni/eco-ci-cd/blob/main/playbooks/ran/hub-sno-oran-setup.yml).

### Without the ocloud CLI

The same inputs, by hand, on top of the hub exports in
[Running the suite](#running-the-suite):

1. **Spoke kubeconfig.** If the hub manages the spoke, the hub stores its admin
   kubeconfig. A stale spoke kubeconfig fails with
   `x509: certificate signed by unknown authority`.

   The commands fetch into a temporary file under a restrictive umask, and replace
   `<spoke-kubeconfig>` only when the fetch succeeds and is not empty:

   ```bash
   rm -f <spoke-kubeconfig>.tmp   # umask only applies to a new file
   (umask 077; set -o pipefail
    kubectl --kubeconfig <hub-kubeconfig> \
      get secret <spoke-name>-admin-kubeconfig -n <spoke-name> \
      -o jsonpath='{.data.kubeconfig}' | base64 -d > <spoke-kubeconfig>.tmp) &&
     test -s <spoke-kubeconfig>.tmp &&
     mv <spoke-kubeconfig>.tmp <spoke-kubeconfig> &&
     export KUBECONFIG=<spoke-kubeconfig>
   ```

2. **Token.** Some installs provide a `test-client` service account bound to
   `oran-o2ims-admin-role`:

   ```bash
   export ECO_CNF_RAN_O2IMS_TOKEN=$(
     kubectl --kubeconfig <hub-kubeconfig> create token test-client -n oran-o2ims --duration=2h
   )
   kubectl --kubeconfig <hub-kubeconfig> get configmap default-ingress-cert \
     -n openshift-config-managed -o jsonpath='{.data.ca-bundle\.crt}' > router-ca.pem
   curl -s --cacert router-ca.pem -H "Authorization: Bearer $ECO_CNF_RAN_O2IMS_TOKEN" \
     "https://o2ims.$ECO_CNF_RAN_HUB_APPS_DOMAIN/O2ims_infrastructureInventory/v2/"
   ```

   The router CA verifies the O2IMS route, so the token is never sent to an
   unverified endpoint.

   The token expires after `--duration`, and `provision` alone can wait up to two hours
   for fulfillment. Mint a fresh token before each phase rather than reusing one across
   phases. The `oran.env` that `ocloud qe env` writes does this on every `source`.

3. **ProvisioningRequest template** (template specs only). The site-config YAML must use
   `templateName: <ct-namespace>~<ct-name>` under `spec`, for example
   `templateName: sno-ran-du-v4-22-15~sno-ran-du`. The suite reads `templateName` and
   `templateParameters` from this file and overrides only `metadata.name` and `templateVersion`
   when loading it. The affix determines the `<affix>-vN` version and the
   `<ct-name>.<affix>-vN` ClusterTemplate resource name.

   ```bash
   export ECO_CNF_RAN_CLUSTER_TEMPLATE_AFFIX=<affix>
   kubectl --kubeconfig <hub-kubeconfig> get provisioningrequest <name> -o yaml > <pr-file>
   export ECO_CNF_RAN_PROVISIONING_REQUEST_PATH=<pr-file>
   ```

The hub and route hostnames must resolve (VPN or lab DNS). If they do not, the hub is
unreachable even though the kubeconfig file exists.

## Known limitations when running outside the vendor lab

The suite is written against the vendor CI lab and makes assumptions that a general
O-Cloud Manager install may not satisfy.

- **OAuth is hard-coded to Keycloak.** The OAuth path uses
  `https://keycloak.<hub-apps-domain>/realms/oran/...`. If the hub does not run Keycloak
  there, use bearer-token mode.
- **Most pre-provisioning and day-2 specs need the full ClusterTemplate family.** Tests
  refer to `<template-name>.<affix>-v1` … `-v20` (invalid template, missing hardware,
  missing boot interface, nonexistent profile, schema/version updates, BMC/BIOS/firmware,
  and so on). A normal install only contains the templates it actually deployed, so most
  of `pre-provision`, `post-provision`, and `metal3-day2` fail until that family exists.
  The `provision` and `template-inventory` specs (including 82941 and 82942) only need a
  validated `-v1` template (`TemplateValid`) and its defaults ConfigMaps.
- **The mock SMO is not deployed by the suite.** Alarms and subscription-notification specs
  need an external `oran-smo-server` deployment and route, registered in the Inventory.
  Without it they fail. `ocloud qe init` deploys and registers one.
- **Some specs depend on a specific ProvisioningRequest.** The specs in
  `oran-post-provision.go` and `oran-day2-metal3.go` pull
  `9c5372f3-ea1d-4a96-8157-b3b874a55cf9` and require it to be `Fulfilled`. Run `provision`
  first, or those specs fail in `BeforeEach`. The `alarms`, `inventory`, and `cluster-api`
  specs share the `post-provision` label but do not need that request.
- **`KUBECONFIG` is overwritten by `provision`.** It must be a writable file path; the phase
  writes the new spoke's admin kubeconfig there and rebuilds the spoke client.
- **Some assertions depend on the hub's inventory.** Inventory and cluster specs compare
  the API to the hub's Agents, BMHs, and CPU topologies. The ClusterResourceType and
  NodeClusterType specs only consider types that a ClusterResource or NodeCluster still
  uses, because O2IMS keeps listing types whose source is gone. 89890 needs the Inventory
  `cloudID` to be set.
- **Each environment variable is documented next to its declaration.**
  [`scripts/check-envvar-docs.sh`](../../../../scripts/check-envvar-docs.sh) maps every
  `config*.go` or `env*.go` file to the README beside its `internal/` directory. Variables in
  the shared `ranconfig` package belong in [`../README.md`](../README.md); a variable declared
  under `oran/internal` belongs in this README.

After `ocloud qe init`, the `inventory`, `cluster-api`, `template-inventory`, `alarms`,
and `security` specs pass in token mode on a single-spoke lab. `provision` needs only the
`-v1` template; `post-provision` and `metal3-day2` still need the full ClusterTemplate
family.

## Running the internal unit tests

The [`internal`](internal) packages have unit tests that need no cluster:

```bash
# All RAN internal packages
make run-ran-pkg-unit-tests

# Just the O-RAN internal packages
UNIT_TEST=true go test -tags=unit_test ./tests/cnf/ran/oran/internal/...
```

## Troubleshooting

- The suite exits before running specs with `can not load ApiClient. Please check your
  KUBECONFIG env var` when `KUBECONFIG` is unset or the file cannot be loaded.
- `BeforeSuite` fails with `Hub cluster must be present` when `ECO_CNF_RAN_KUBECONFIG_HUB`
  is unset or the hub is unreachable.
- Failed OAuth construction usually means the Keycloak route does not resolve or the client
  certificate secret is missing; check `ECO_CNF_RAN_O2IMS_*` and the hub's
  `<hub-apps-domain>`.
- Using `!` in `ECO_TEST_LABELS` (for example `"oran && !alarms"`) may require `set +H`
  first in interactive bash, or you will see `bash: !alarms: event not found`.

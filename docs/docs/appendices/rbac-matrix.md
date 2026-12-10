# Identities and RBAC

This page lists every identity Stratum creates or ships, and every right it
grants: client certificates, ServiceAccounts, Roles, ClusterRoles and their
bindings. Use it to review a cluster's access or to answer an audit.

The [generated reference](#generated-reference) at the end shows each object
exactly as this release ships it. The tables above it say why each one exists,
when it is created, and whether it is broader than its job needs. A test in the
source tree checks this page against the code: the build fails when Stratum
ships an object, certificate or add-on version this page does not list, or when
the page lists one Stratum no longer ships.

## Broad rights

These identities hold more than a narrow job would need. Each is either
required for what it does, or upstream's choice for an add-on Stratum installs.

| Identity | Right | Why it is there |
|---|---|---|
| `super-admin.conf` (`CN=super-admin`, group `system:masters`) | Every right; RBAC never applies | Stratum's own identity: the operator runs with it, so every manifest it applies goes through it, and so does every HelmChart in a privileged namespace, by default `kube-system`. A HelmChart in any other namespace is installed as the user who requested it, under that user's RBAC; see [HelmChart installs run as the requester](../cluster-admin/hardening.md#helmchart-installs-run-as-the-requester). The start-up bindings, certificate rotation, snapshot restore and upgrades use it too. It must work when RBAC is broken. Root-only, on control planes only. See [admin.conf and super-admin.conf](../cluster-admin/hardening.md#adminconf-and-super-adminconf). |
| `front-proxy-client.key`, and `front-proxy-ca.key`, which can sign another | Can act as any user or group, `system:masters` included | The API server trusts the `X-Remote-User` and `X-Remote-Group` headers of a client that holds this certificate. That is how it passes a caller's identity to an extension API server. Root-only, on control planes only. See [The front-proxy client key](../cluster-admin/hardening.md#the-front-proxy-client-key). |
| `admin.conf` (group `stratum:cluster-admins`) | `cluster-admin` | The node administrator's kubeconfig. Revocable for every control plane at once by deleting one binding. |
| `stratum-dashboard/stratum-dashboard-admin` | `cluster-admin` | The dashboard's admin sign-in, with its token stored in a Secret that does not expire: anyone who can read Secrets in `stratum-dashboard` holds cluster-admin. It exists only with `tokenSecrets: true`, the default. With `tokenSecrets: false` Stratum ships neither sign-in account, and people sign in with short-lived tokens of their own ServiceAccounts. |
| `kube-system/cilium-operator` | `get`, `list`, `watch` on Secrets in every namespace; create and delete DaemonSets in `kube-system` | Upstream Cilium's ClusterRole and its `cilium-operator-ztunnel` Role. The Secrets read reaches the dashboard's admin token, where one exists, and the operator's requester-signing key (`kube-system/stratum-operator-requester-hmac`), which signs the requester of every HelmChart. A DaemonSet in `kube-system` can run a privileged pod on every node, control planes included. |
| `kube-system/cilium`, with `bgpControlPlane: true` | `get`, `list`, `watch` on every Secret in `kube-system` | Upstream Cilium reads BGP peer passwords from `kube-system`. That namespace also holds join tokens (`bootstrap-token-*`), the encrypted `stratum-certs` Secret, the dashboard's CA and the operator's requester-signing key (`stratum-operator-requester-hmac`). Off by default. |
| `local-path-storage/local-path-provisioner-service-account` | Create, update and delete Pods in `local-path-storage`, a namespace labelled `privileged` | Upstream local-path's Role: the provisioner starts helper pods that mount a host path as root. Whoever holds this account can run a privileged pod on any node, control planes included. |

## Stratum's own objects

| Identity | What it is for | When it exists |
|---|---|---|
| `ClusterRoleBinding stratum:cluster-admins` | Gives `admin.conf`'s group `cluster-admin`. | Created once per cluster by the first controller; a restart does not put it back after you delete it. See [admin.conf and super-admin.conf](../cluster-admin/hardening.md#adminconf-and-super-adminconf). |
| `ClusterRoleBinding stratum:kube-apiserver-kubelet-admin` | Lets the API server reach kubelets, for `kubectl logs` and `exec`. | Every controller restores it at start. See [The apiserver's kubelet client](../cluster-admin/hardening.md#the-apiservers-kubelet-client). |
| `ClusterRoleBinding stratum-csr-autoapprove` | Keeps Stratum's binding to upstream's node-client auto-approval ClusterRole in place with no subjects. Earlier releases create it with the join-token group if it is missing, so keeping it empty means no bootstrap token gets a client certificate approved without Stratum. | Before any join token is published. The operator restores it on every approval pass; with the operator off, each controller restores it at start. |
| `ClusterRoleBinding stratum-node-bootstrapper` | Lets a join token's group submit the joining kubelet's certificate request. | With the first join token. |
| `ClusterRoleBinding stratum-csr-renewal` | Lets a kubelet request the renewal of its own client certificate. | With the first join token. |
| `Role kube-public/stratum:cluster-info` | Lets anyone read the `cluster-info` and `stratum-kubelet-client-ca` ConfigMaps, which a joining node checks against its join token. Both hold public certificates only. | With the first join token. |
| `RoleBinding kube-public/stratum:cluster-info` | Grants that Role to `system:anonymous`. | With the first join token. |
| `Role kube-system/stratum:certs-reader` | Lets a joining control plane read the encrypted `stratum-certs` Secret and take the maintenance lease. See [The join token's maintenance fence](../cluster-admin/hardening.md#the-join-tokens-maintenance-fence). | With the first control-plane join token, and whenever the shared certificates are uploaded again. |
| `RoleBinding kube-system/stratum:certs-reader` | Grants that Role to the group only a control-plane join token carries. | With the first control-plane join token, and whenever the shared certificates are uploaded again. |
| `Role kube-system/stratum:kube-vip` | Lets kube-vip create its election lease and update it by name. See [kube-vip's identity](../cluster-admin/hardening.md#kube-vips-identity). | On a cluster with a VIP; every controller checks it every five minutes. |
| `RoleBinding kube-system/stratum:kube-vip` | Grants that Role to the user `system:kube-vip`. | On a cluster with a VIP. |
| `ClusterRoleBinding stratum:node-proxier` | Gives every kubelet credential the built-in `system:node-proxier` role, which reads Services, EndpointSlices and Nodes. A Windows worker's kube-proxy runs with its kubelet's credential. See [Routes for Windows workers](../networking-storage/index.md#routes-for-windows-workers). | On every cluster that runs the operator, which puts it back within five minutes if it is edited or deleted. |
| `Role kube-system/stratum:node-routes` | Lets a node read the `stratum-node-routes` ConfigMap, which carries `spec.network.windowsNodeRoutes`, and no other. | On every cluster that runs the operator, which puts it back within five minutes if it is edited or deleted. |
| `RoleBinding kube-system/stratum:node-routes` | Grants that Role to the group every kubelet credential carries, `system:nodes`. | On every cluster that runs the operator, which puts it back within five minutes if it is edited or deleted. |
| `ClusterRole stratum:viewer` | A read-only role for a person: no Secrets, no RBAC objects, no changes. Stratum binds it to nobody. See [User roles](../cluster-admin/hardening.md#user-roles). | On every cluster that runs the operator, which puts it back within five minutes if it is edited or deleted. |
| `ClusterRole stratum:operator-l2` | `stratum:viewer` plus node maintenance: cordon, taint, drain, hold and release. Stratum binds it to nobody. See [User roles](../cluster-admin/hardening.md#user-roles). | On every cluster that runs the operator, which puts it back within five minutes if it is edited or deleted. |
| `ClusterRole stratum:access-proxy` | Lets an access proxy's agent act by impersonation for the people you list, in the group `stratum:operators-l2` or `stratum:viewers`, for the requests `stratum:operator-l2` can make, API discovery and self reviews. It grants nothing in the agent's own name. Stratum binds it to nobody. See [Access through a proxy](../cluster-admin/hardening.md#access-through-a-proxy). | On every cluster that runs the operator, which puts it back within five minutes if it is edited or deleted. |
| `ServiceAccount stratum-dashboard/stratum-dashboard` | The dashboard pod's own account. No Stratum binding names it. | With the dashboard. |
| `ServiceAccount stratum-dashboard/stratum-dashboard-admin` | The admin sign-in, bound to `cluster-admin`. Listed under [Broad rights](#broad-rights). | With the dashboard and `tokenSecrets: true`, the default. |
| `ServiceAccount stratum-dashboard/stratum-dashboard-viewer` | The read-only sign-in, bound to `view`, which cannot read Secrets. | With the dashboard and `tokenSecrets: true`, the default. |
| `ClusterRoleBinding stratum-dashboard-admin` | Binds `stratum-dashboard-admin` to `cluster-admin`. | With the dashboard and `tokenSecrets: true`, the default. |
| `ClusterRoleBinding stratum-dashboard-viewer` | Binds `stratum-dashboard-viewer` to `view`. | With the dashboard and `tokenSecrets: true`, the default. |

## Certificates on a control plane

Each control plane holds these client certificates under
`/var/lib/stratum/pki`, root-only. A worker holds only its kubelet's.

| Identity | What it is for |
|---|---|
| `Certificate admin` | `admin.conf`, for people and `stratum kubectl`. |
| `Certificate super-admin` | `super-admin.conf`, for Stratum itself. Listed under [Broad rights](#broad-rights). |
| `Certificate controller-manager` | kube-controller-manager. Each controller then runs as its own ServiceAccount (`--use-service-account-credentials`). |
| `Certificate scheduler` | kube-scheduler. |
| `Certificate kubelet` | The node's kubelet, limited by the Node authorizer to its own node. |
| `Certificate kube-vip` | kube-vip. Issued on every control plane, used only on a cluster with a VIP. No group, and no rights without the VIP's Role. |
| `Certificate apiserver` | The API server's serving certificate, which also carries client use. |
| `Certificate apiserver-kubelet-client` | The API server's client to kubelets. |
| `Certificate apiserver-etcd-client` | The API server's client to etcd, under etcd's own CA. See [etcd's trust domain](../cluster-admin/hardening.md#etcds-trust-domain). |
| `Certificate etcd` | etcd's peer and serving certificate. |
| `Certificate front-proxy-client` | The API server's client to extension API servers. Listed under [Broad rights](#broad-rights). See [The front-proxy client key](../cluster-admin/hardening.md#the-front-proxy-client-key). |

## Other identities

These are not objects Stratum renders, so the generated reference does not show
them.

| Identity | What it is |
|---|---|
| Join tokens (`kube-system/bootstrap-token-*`) | Group `system:bootstrappers:stratum:nodes`; a control-plane token adds `system:bootstrappers:stratum:control-planes`. A token expires after 24 hours by default. `stratum token create --ttl` sets another lifetime, and `--ttl 0` creates a token that never expires. |
| Kubelet certificate requests | `system:node:<node>` in `system:nodes`. The Stratum operator approves a joining kubelet's client request and kubelet serving requests. A kubelet's renewal of its own client certificate is approved by Kubernetes' own approver, through `stratum-csr-renewal`. |
| The etcd probe certificate | A throwaway kubelet-shaped certificate under the cluster root, held in memory only, to check that etcd refuses it. |
| User certificates (`stratum certs issue-user`) | A person's client certificate: the user name and groups you give it, none starting with `system:` or `stratum:`. It carries no rights until you bind a role to the name or a group. It lasts at most the cluster maximum, 30 days by default. See [User certificates](../cluster-admin/certificates.md#user-certificates). |
| The Stratum operator | Runs on control planes with `super-admin.conf`; see [Broad rights](#broad-rights). |
| kube-controller-manager's controllers | Kubernetes' own per-controller ServiceAccounts in `kube-system`. |
| `stratum mcp` | Its generic Kubernetes tools use the kubeconfig you give it, else `admin.conf`; [MCP Server](../cluster-admin/mcp.md#least-privilege) shows a least-privilege account. Its node-local tools (the token, certificate-rotation, upgrade, rollback, snapshot-restore and uninstall tools) always use this node's own `super-admin.conf`, limited only by the tier flags and by running as root; see [The destructive tier](../cluster-admin/mcp.md#the-destructive-tier). |

## Third-party add-ons

Stratum installs these from upstream manifests, with upstream's RBAC. A new
version fails the check until its row here names it, so each version's RBAC gets
a review.

| Identity | What it is |
|---|---|
| `Component cilium v1.20.5` | The network. The agent and operator RBAC is upstream's; see [Broad rights](#broad-rights). |
| `Component coredns 1.15.0` | Cluster DNS; reads Services, Pods, Namespaces and EndpointSlices. |
| `Component local-path v0.0.37` | The local-path storage provisioner; manages PersistentVolumes and its helper pods. |

## Generated reference

<!-- Generated: go test ./tools/rbacmatrix -update -->

### Client certificates

| Certificate | CN | O |
|---|---|---|
| `Certificate etcd` | `etcd` | none |
| `Certificate apiserver` | `kube-apiserver` | none |
| `Certificate apiserver-etcd-client` | `kube-apiserver-etcd-client` | none |
| `Certificate apiserver-kubelet-client` | `kube-apiserver-kubelet-client` | none |
| `Certificate admin` | `admin` | stratum:cluster-admins |
| `Certificate super-admin` | `super-admin` | system:masters |
| `Certificate controller-manager` | `system:kube-controller-manager` | none |
| `Certificate scheduler` | `system:kube-scheduler` | none |
| `Certificate kubelet` | `system:node:<node>` | system:nodes |
| `Certificate kube-vip` | `system:kube-vip` | none |
| `Certificate front-proxy-client` | `front-proxy-client` | none |

### Third-party versions

| Component | Version |
|---|---|
| cilium | `v1.20.5` |
| coredns | `1.15.0` |
| local-path | `v0.0.37` |

### ServiceAccounts

| ServiceAccount | From |
|---|---|
| `ServiceAccount kube-system/cilium` | cilium |
| `ServiceAccount kube-system/cilium-envoy` | cilium |
| `ServiceAccount kube-system/cilium-operator` | cilium |
| `ServiceAccount kube-system/coredns` | coredns |
| `ServiceAccount local-path-storage/local-path-provisioner-service-account` | local-path |
| `ServiceAccount stratum-dashboard/stratum-dashboard` | Stratum |
| `ServiceAccount stratum-dashboard/stratum-dashboard-admin` | Stratum |
| `ServiceAccount stratum-dashboard/stratum-dashboard-viewer` | Stratum |

### Roles and ClusterRoles

| Role | From | Aggregates to | Rules |
|---|---|---|---|
| `ClusterRole cilium` | cilium |  | `networking.k8s.io: networkpolicies` get, list, watch<br>`discovery.k8s.io: endpointslices` get, list, watch<br>`core: namespaces, services, pods, nodes` get, list, watch<br>`coordination.k8s.io: leases` create, get, update, list, delete<br>`apiextensions.k8s.io: customresourcedefinitions` list, watch, get<br>`cilium.io: ciliumloadbalancerippools, ciliumbgpnodeconfigs, ciliumbgpadvertisements, ciliumbgppeerconfigs, ciliumclusterwideenvoyconfigs, ciliumclusterwidenetworkpolicies, ciliumegressgatewaypolicies, ciliumendpoints, ciliumendpointslices, ciliumenvoyconfigs, ciliumidentities, ciliumlocalredirectpolicies, ciliumnetworkpolicies, ciliumnodes, ciliumnodeconfigs, ciliumcidrgroups, ciliuml2announcementpolicies, ciliumpodippools, ciliumdatapathplugins` list, watch<br>`cilium.io: ciliumidentities, ciliumendpoints, ciliumnodes` create<br>`cilium.io: ciliumidentities` update<br>`cilium.io: ciliumendpoints` delete, get<br>`cilium.io: ciliumnodes, ciliumnodes/status` get, update<br>`cilium.io: ciliumendpoints/status, ciliumendpoints, ciliuml2announcementpolicies/status, ciliumbgpnodeconfigs/status` patch |
| `ClusterRole cilium-operator` | cilium |  | `core: pods` get, list, watch, delete<br>`core: configmaps (cilium-config)` patch<br>`core: nodes` list, watch<br>`core: nodes, nodes/status` patch<br>`discovery.k8s.io: endpointslices` get, list, watch<br>`core: services/status` update, patch<br>`core: namespaces, secrets, serviceaccounts` get, list, watch<br>`core: services` get, list, watch<br>`cilium.io: ciliumnetworkpolicies, ciliumclusterwidenetworkpolicies` create, update, deletecollection, patch, get, list, watch<br>`cilium.io: ciliumnetworkpolicies/status, ciliumclusterwidenetworkpolicies/status` patch, update<br>`cilium.io: ciliumendpoints, ciliumidentities` delete, list, watch<br>`cilium.io: ciliumidentities` update<br>`cilium.io: ciliumnodes` create, update, get, list, watch, delete<br>`cilium.io: ciliumnodes/status` update<br>`cilium.io: ciliumendpointslices, ciliumenvoyconfigs, ciliumbgpclusterconfigs, ciliumbgpnodeconfigoverrides, ciliumbgppeerconfigs, ciliumbgpadvertisements, ciliumbgpnodeconfigs, ciliumcidrgroups` create, update, get, list, watch, delete, patch<br>`cilium.io: ciliumbgpclusterconfigs/status, ciliumbgppeerconfigs/status` update<br>`apiextensions.k8s.io: customresourcedefinitions` create, get, list, watch<br>`apiextensions.k8s.io: customresourcedefinitions (ciliumloadbalancerippools.cilium.io, ciliumbgpclusterconfigs.cilium.io, ciliumbgppeerconfigs.cilium.io, ciliumbgpadvertisements.cilium.io, ciliumbgpnodeconfigs.cilium.io, ciliumbgpnodeconfigoverrides.cilium.io, ciliumclusterwideenvoyconfigs.cilium.io, ciliumclusterwidenetworkpolicies.cilium.io, ciliumegressgatewaypolicies.cilium.io, ciliumendpoints.cilium.io, ciliumendpointslices.cilium.io, ciliumenvoyconfigs.cilium.io, ciliumidentities.cilium.io, ciliumlocalredirectpolicies.cilium.io, ciliumnetworkpolicies.cilium.io, ciliumnodes.cilium.io, ciliumnodeconfigs.cilium.io, ciliumcidrgroups.cilium.io, ciliuml2announcementpolicies.cilium.io, ciliumpodippools.cilium.io, ciliumgatewayclassconfigs.cilium.io, ciliumdatapathplugins.cilium.io)` update<br>`apiextensions.k8s.io: customresourcedefinitions/status (ciliumbgpclusterconfigs.cilium.io, ciliumbgppeerconfigs.cilium.io, ciliumbgpadvertisements.cilium.io, ciliumbgpnodeconfigs.cilium.io, ciliumbgpnodeconfigoverrides.cilium.io)` update<br>`cilium.io: ciliumloadbalancerippools, ciliumpodippools, ciliumbgppeerconfigs, ciliumdatapathplugins` get, list, watch<br>`cilium.io: ciliumpodippools` create<br>`cilium.io: ciliumloadbalancerippools/status` patch<br>`coordination.k8s.io: leases` create, get, update<br>`cilium.io: ciliumendpointslices` deletecollection |
| `ClusterRole local-path-provisioner-role` | local-path |  | `core: nodes, persistentvolumeclaims, configmaps, pods, pods/log` get, list, watch<br>`core: persistentvolumes` get, list, watch, create, patch, update, delete<br>`core: events` create, patch<br>`storage.k8s.io: storageclasses` get, list, watch |
| `ClusterRole stratum:access-proxy` | Stratum |  | `authentication.k8s.io: groups (stratum:operators-l2, stratum:viewers)` impersonate:user-info<br>`core: configmaps, endpoints, events, limitranges, namespaces, nodes, persistentvolumeclaims, persistentvolumes, pods, replicationcontrollers, resourcequotas, serviceaccounts, services` impersonate-on:user-info:get, impersonate-on:user-info:list, impersonate-on:user-info:watch<br>`core: pods/log` impersonate-on:user-info:get<br>`apps: controllerrevisions, daemonsets, deployments, replicasets, statefulsets` impersonate-on:user-info:get, impersonate-on:user-info:list, impersonate-on:user-info:watch<br>`autoscaling: horizontalpodautoscalers` impersonate-on:user-info:get, impersonate-on:user-info:list, impersonate-on:user-info:watch<br>`batch: cronjobs, jobs` impersonate-on:user-info:get, impersonate-on:user-info:list, impersonate-on:user-info:watch<br>`policy: poddisruptionbudgets` impersonate-on:user-info:get, impersonate-on:user-info:list, impersonate-on:user-info:watch<br>`networking.k8s.io: ingressclasses, ingresses, networkpolicies` impersonate-on:user-info:get, impersonate-on:user-info:list, impersonate-on:user-info:watch<br>`discovery.k8s.io: endpointslices` impersonate-on:user-info:get, impersonate-on:user-info:list, impersonate-on:user-info:watch<br>`events.k8s.io: events` impersonate-on:user-info:get, impersonate-on:user-info:list, impersonate-on:user-info:watch<br>`storage.k8s.io: csidrivers, csinodes, storageclasses, volumeattachments` impersonate-on:user-info:get, impersonate-on:user-info:list, impersonate-on:user-info:watch<br>`node.k8s.io: runtimeclasses` impersonate-on:user-info:get, impersonate-on:user-info:list, impersonate-on:user-info:watch<br>`scheduling.k8s.io: priorityclasses` impersonate-on:user-info:get, impersonate-on:user-info:list, impersonate-on:user-info:watch<br>`coordination.k8s.io: leases` impersonate-on:user-info:get, impersonate-on:user-info:list, impersonate-on:user-info:watch<br>`apiextensions.k8s.io: customresourcedefinitions` impersonate-on:user-info:get, impersonate-on:user-info:list, impersonate-on:user-info:watch<br>`stratum.ciq.com: helmchartconfigs, helmcharts` impersonate-on:user-info:get, impersonate-on:user-info:list, impersonate-on:user-info:watch<br>`cilium.io: ciliumclusterwidenetworkpolicies, ciliuml2announcementpolicies, ciliumloadbalancerippools, ciliumnetworkpolicies` impersonate-on:user-info:get, impersonate-on:user-info:list, impersonate-on:user-info:watch<br>`core: nodes` impersonate-on:user-info:patch, impersonate-on:user-info:update<br>`core: pods/eviction` impersonate-on:user-info:create<br>`authorization.k8s.io: selfsubjectaccessreviews, selfsubjectrulesreviews` impersonate-on:user-info:create<br>`authentication.k8s.io: selfsubjectreviews` impersonate-on:user-info:create<br>`URLs /api, /api/*, /apis, /apis/*, /openapi, /openapi/*, /version` impersonate-on:user-info:get |
| `ClusterRole stratum:operator-l2` | Stratum |  | `core: configmaps, endpoints, events, limitranges, namespaces, nodes, persistentvolumeclaims, persistentvolumes, pods, replicationcontrollers, resourcequotas, serviceaccounts, services` get, list, watch<br>`core: pods/log` get<br>`apps: controllerrevisions, daemonsets, deployments, replicasets, statefulsets` get, list, watch<br>`autoscaling: horizontalpodautoscalers` get, list, watch<br>`batch: cronjobs, jobs` get, list, watch<br>`policy: poddisruptionbudgets` get, list, watch<br>`networking.k8s.io: ingressclasses, ingresses, networkpolicies` get, list, watch<br>`discovery.k8s.io: endpointslices` get, list, watch<br>`events.k8s.io: events` get, list, watch<br>`storage.k8s.io: csidrivers, csinodes, storageclasses, volumeattachments` get, list, watch<br>`node.k8s.io: runtimeclasses` get, list, watch<br>`scheduling.k8s.io: priorityclasses` get, list, watch<br>`coordination.k8s.io: leases` get, list, watch<br>`apiextensions.k8s.io: customresourcedefinitions` get, list, watch<br>`stratum.ciq.com: helmchartconfigs, helmcharts` get, list, watch<br>`cilium.io: ciliumclusterwidenetworkpolicies, ciliuml2announcementpolicies, ciliumloadbalancerippools, ciliumnetworkpolicies` get, list, watch<br>`core: nodes` patch, update<br>`core: pods/eviction` create<br>`stratum.ciq.com: nodes` maintain |
| `ClusterRole stratum:viewer` | Stratum |  | `core: configmaps, endpoints, events, limitranges, namespaces, nodes, persistentvolumeclaims, persistentvolumes, pods, replicationcontrollers, resourcequotas, serviceaccounts, services` get, list, watch<br>`core: pods/log` get<br>`apps: controllerrevisions, daemonsets, deployments, replicasets, statefulsets` get, list, watch<br>`autoscaling: horizontalpodautoscalers` get, list, watch<br>`batch: cronjobs, jobs` get, list, watch<br>`policy: poddisruptionbudgets` get, list, watch<br>`networking.k8s.io: ingressclasses, ingresses, networkpolicies` get, list, watch<br>`discovery.k8s.io: endpointslices` get, list, watch<br>`events.k8s.io: events` get, list, watch<br>`storage.k8s.io: csidrivers, csinodes, storageclasses, volumeattachments` get, list, watch<br>`node.k8s.io: runtimeclasses` get, list, watch<br>`scheduling.k8s.io: priorityclasses` get, list, watch<br>`coordination.k8s.io: leases` get, list, watch<br>`apiextensions.k8s.io: customresourcedefinitions` get, list, watch<br>`stratum.ciq.com: helmchartconfigs, helmcharts` get, list, watch<br>`cilium.io: ciliumclusterwidenetworkpolicies, ciliuml2announcementpolicies, ciliumloadbalancerippools, ciliumnetworkpolicies` get, list, watch |
| `ClusterRole system:coredns` | coredns |  | `core: endpoints, services, pods, namespaces` list, watch<br>`discovery.k8s.io: endpointslices` list, watch |
| `Role cilium-secrets/cilium-operator-tlsinterception-secrets` | cilium |  | `core: secrets` create, delete, update, patch |
| `Role cilium-secrets/cilium-tlsinterception-secrets` | cilium |  | `core: secrets` get, list, watch |
| `Role kube-public/stratum:cluster-info` | Stratum |  | `core: configmaps (cluster-info, stratum-kubelet-client-ca)` get |
| `Role kube-system/cilium-bgp-control-plane-secrets` | cilium |  | `core: secrets` get, list, watch |
| `Role kube-system/cilium-config-agent` | cilium |  | `core: configmaps` get, list, watch |
| `Role kube-system/cilium-operator-ztunnel` | cilium |  | `apps: daemonsets` create, delete, get, list, watch<br>`core: serviceaccounts` get, list, watch |
| `Role kube-system/stratum:certs-reader` | Stratum |  | `core: secrets (stratum-certs)` get<br>`coordination.k8s.io: leases (stratum-cluster-maintenance, stratum-cluster-upgrade)` delete, get, update<br>`coordination.k8s.io: leases` create |
| `Role kube-system/stratum:kube-vip` | Stratum |  | `coordination.k8s.io: leases` create<br>`coordination.k8s.io: leases (plndr-cp-lock)` get, update |
| `Role kube-system/stratum:node-routes` | Stratum |  | `core: configmaps (stratum-node-routes)` get |
| `Role local-path-storage/local-path-provisioner-role` | local-path |  | `core: pods` get, list, watch, create, patch, update, delete |

### Bindings

| Binding | From | Role | Subjects |
|---|---|---|---|
| `ClusterRoleBinding cilium` | cilium | ClusterRole `cilium` | ServiceAccount `kube-system/cilium` |
| `ClusterRoleBinding cilium-operator` | cilium | ClusterRole `cilium-operator` | ServiceAccount `kube-system/cilium-operator` |
| `ClusterRoleBinding local-path-provisioner-bind` | local-path | ClusterRole `local-path-provisioner-role` | ServiceAccount `local-path-storage/local-path-provisioner-service-account` |
| `ClusterRoleBinding stratum-csr-autoapprove` | Stratum | ClusterRole `system:certificates.k8s.io:certificatesigningrequests:nodeclient` | none |
| `ClusterRoleBinding stratum-csr-renewal` | Stratum | ClusterRole `system:certificates.k8s.io:certificatesigningrequests:selfnodeclient` | Group `system:nodes` |
| `ClusterRoleBinding stratum-dashboard-admin` | Stratum | ClusterRole `cluster-admin` | ServiceAccount `stratum-dashboard/stratum-dashboard-admin` |
| `ClusterRoleBinding stratum-dashboard-viewer` | Stratum | ClusterRole `view` | ServiceAccount `stratum-dashboard/stratum-dashboard-viewer` |
| `ClusterRoleBinding stratum-node-bootstrapper` | Stratum | ClusterRole `system:node-bootstrapper` | Group `system:bootstrappers:stratum:nodes` |
| `ClusterRoleBinding stratum:cluster-admins` | Stratum | ClusterRole `cluster-admin` | Group `stratum:cluster-admins` |
| `ClusterRoleBinding stratum:kube-apiserver-kubelet-admin` | Stratum | ClusterRole `system:kubelet-api-admin` | User `kube-apiserver-kubelet-client` |
| `ClusterRoleBinding stratum:node-proxier` | Stratum | ClusterRole `system:node-proxier` | Group `system:nodes` |
| `ClusterRoleBinding system:coredns` | coredns | ClusterRole `system:coredns` | ServiceAccount `kube-system/coredns` |
| `RoleBinding cilium-secrets/cilium-operator-tlsinterception-secrets` | cilium | Role `cilium-operator-tlsinterception-secrets` | ServiceAccount `kube-system/cilium-operator` |
| `RoleBinding cilium-secrets/cilium-tlsinterception-secrets` | cilium | Role `cilium-tlsinterception-secrets` | ServiceAccount `kube-system/cilium` |
| `RoleBinding kube-public/stratum:cluster-info` | Stratum | Role `stratum:cluster-info` | User `system:anonymous` |
| `RoleBinding kube-system/cilium-bgp-control-plane-secrets` | cilium | Role `cilium-bgp-control-plane-secrets` | ServiceAccount `kube-system/cilium` |
| `RoleBinding kube-system/cilium-config-agent` | cilium | Role `cilium-config-agent` | ServiceAccount `kube-system/cilium` |
| `RoleBinding kube-system/cilium-operator-ztunnel` | cilium | Role `cilium-operator-ztunnel` | ServiceAccount `kube-system/cilium-operator` |
| `RoleBinding kube-system/stratum:certs-reader` | Stratum | Role `stratum:certs-reader` | Group `system:bootstrappers:stratum:control-planes` |
| `RoleBinding kube-system/stratum:kube-vip` | Stratum | Role `stratum:kube-vip` | User `system:kube-vip` |
| `RoleBinding kube-system/stratum:node-routes` | Stratum | Role `stratum:node-routes` | Group `system:nodes` |
| `RoleBinding local-path-storage/local-path-provisioner-bind` | local-path | Role `local-path-provisioner-role` | ServiceAccount `local-path-storage/local-path-provisioner-service-account` |

<!-- End of generated section -->

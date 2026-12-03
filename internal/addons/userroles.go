package addons

import _ "embed"

// UserRolesFile is the staged file of the user roles: the ClusterRoles for
// people and for an access proxy's agent, and the admission policy that holds
// stratum:operator-l2 to node maintenance.
//
// It is staged in the node-mark stack's directory, which every release cleans
// on each start, and not in a stack of its own. A control plane rolled back to
// a release from before the roles would keep a directory of the file's own,
// its operator would count the file in the staged tree's digest, and it would
// apply and prune no add-on at all. In the node-mark directory, the
// rolled-back start removes the file as one it did not render, and its
// operator prunes the roles.
const UserRolesFile = "node-mark/user-roles.yaml"

//go:embed manifests/user-roles.yaml
var userRolesYAML []byte

// RenderUserRoles is the content of UserRolesFile.
func RenderUserRoles() []byte { return userRolesYAML }

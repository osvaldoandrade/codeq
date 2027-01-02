package access

// The routes about the members of the cluster.
const (
	addsMember    = "POST /v1/codeq/admin/cluster/members"
	removesMember = "DELETE /v1/codeq/admin/cluster/members/:id"
	movesLead     = "POST /v1/codeq/admin/cluster/transfer"
	keepsRecord   = "POST /v1/codeq/admin/cluster/node/transferred"
)

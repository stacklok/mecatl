package groupstorage

// Generation is a backend-minted monotonic fencing token for one incarnation
// of group lease authority, scoped to a single resource group. Zero is unset
// and invalid. Ordering and increment are backend-internal; callers must not
// compute successors or derive authority by comparing generations.
type Generation uint64

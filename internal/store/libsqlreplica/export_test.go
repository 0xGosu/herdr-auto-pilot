package libsqlreplica

import "time"

// SetPushBudget shortens what one Push may take.
func (d *DB) SetPushBudget(b time.Duration) { d.pushBudget = b }

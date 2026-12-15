package verbs

import "time"

// SetListLimit sets how long a verb waits for git to list a checkout, and
// returns what puts it back.
func SetListLimit(limit time.Duration) func() {
	was := listLimit
	listLimit = limit
	return func() { listLimit = was }
}

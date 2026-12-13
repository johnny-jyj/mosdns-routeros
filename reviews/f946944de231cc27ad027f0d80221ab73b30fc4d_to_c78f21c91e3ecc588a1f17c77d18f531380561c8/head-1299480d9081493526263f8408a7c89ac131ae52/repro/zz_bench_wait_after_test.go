package routeros

import "time"

// The limit of the DNS wait, after timeout and wait_timeout were separated.
func cmpSetWait(r *RouterOS, d time.Duration) { r.waitTimeout = d }

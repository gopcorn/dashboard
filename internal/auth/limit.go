package auth

import "time"

// LockFor says how long a key (a user name or an address) is locked after n failures in a row.
// The first 4 failures only slow the answer; from the 5th the key is locked, for twice as long each time, up to an hour.
func LockFor(n int) time.Duration {
	if n < 5 {
		return 0
	}
	d := 30 * time.Second
	for i := 5; i < n && d < time.Hour; i++ {
		d *= 2
	}
	if d > time.Hour {
		d = time.Hour
	}
	return d
}

// DelayFor is the pause before a failed sign-in is answered.
func DelayFor(n int) time.Duration {
	if n > 4 {
		n = 4
	}
	return time.Duration(n) * 300 * time.Millisecond
}

// Package flock takes and releases an exclusive, non-blocking advisory lock
// on an open file. The kernel drops the lock when the holder's descriptor is
// closed or the holder dies.
package flock

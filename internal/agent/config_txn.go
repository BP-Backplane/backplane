package agent

import "sync"

// configTxnMu serializes agent configuration transactions (systemd unit
// editing, apt sources, package source editing) across their entire
// capture-backup -> write -> validate -> reload/update -> rollback lifecycle.
//
// Agent command streams execute concurrently; without this lock a failing
// earlier operation can restore its stale backup on top of a configuration
// committed by a later operation.
var configTxnMu sync.Mutex

// beginConfigTxn acquires the configuration transaction lock. Callers must
// release it with configTxnMu.Unlock() before returning.
func beginConfigTxn() { configTxnMu.Lock() }

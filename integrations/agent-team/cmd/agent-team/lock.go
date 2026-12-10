package main

import (
	"fmt"

	"github.com/gofrs/flock"
)

// lockDatabase keeps one scheduler per team database. A second scheduler
// would admit the same jobs on separate connections.
func lockDatabase(database string) (*flock.Flock, error) {
	lock := flock.New(database + ".service-lock")
	ok, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("another agent-team serve already uses %s", database)
	}
	return lock, nil
}

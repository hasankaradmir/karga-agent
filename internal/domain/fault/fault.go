// Package fault holds the kinds of error the domain's rules return; the ports and the adapters share
// them (ports.ErrInvalid is ErrInvalid), so a caller checks one value whichever layer failed.
package fault

import "errors"

// ErrInvalid marks what the caller asked for as not valid (a setting, a document, a request).
var ErrInvalid = errors.New("invalid")

// Invalid marks err as the caller's (a package that does not render, values that do not validate):
// errors.Is finds ErrInvalid in it, and its message is unchanged.
func Invalid(err error) error { return invalid{err} }

type invalid struct{ error }

func (e invalid) Unwrap() error { return e.error }

func (invalid) Is(target error) bool { return target == ErrInvalid }

// ErrConflict marks what clashes with something that exists already (a name, an address).
var ErrConflict = errors.New("already exists")

// ErrPortInUse marks a port, listener or route that something else holds already.
var ErrPortInUse = errors.New("port already in use")

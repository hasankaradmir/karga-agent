package ports

import (
	"errors"

	"github.com/hasankaradmir/karga-agent/internal/domain/fault"
)

// Errors every Runtime implementation wraps (with %w) so callers can react to them.
var (
	ErrNotFound      = errors.New("not found")
	ErrConflict      = fault.ErrConflict
	ErrPortInUse     = fault.ErrPortInUse
	ErrImageNotFound = errors.New("image not found")
	ErrUnavailable   = errors.New("runtime unavailable")
	ErrPermission    = errors.New("permission denied")
	// ErrSubnetTaken is a network's subnet that another network of the runtime overlaps.
	ErrSubnetTaken = errors.New("subnet overlaps another network")
	// ErrInvalid marks a request that cannot be done as asked (a package that does not render,
	// settings that do not validate): the caller must change it.
	ErrInvalid = fault.ErrInvalid
)

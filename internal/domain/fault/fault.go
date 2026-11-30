// Package fault holds the kinds of error the domain's rules return; the ports and the adapters share
// them (ports.ErrInvalid is ErrInvalid), so a caller checks one value whichever layer failed.
package fault

import "errors"

// ErrInvalid marks what the caller asked for as not valid (a setting, a document, a request).
var ErrInvalid = errors.New("invalid")

//go:build !unix

package cluster

import (
	"context"
	"errors"
)

type local struct{}

func (*local) stop() error { return nil }

// Start is not available here, as the temporary server needs a Unix socket.
func Start(context.Context, Options) (*Server, error) {
	return nil, errors.New("temporary servers need a Unix system. Use --server with a server that Drydock may create databases on")
}

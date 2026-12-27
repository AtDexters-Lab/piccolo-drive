package remote

import (
	"errors"
	"net"
)

func pair() (a, b net.Conn, err error) { return nil, nil, errors.ErrUnsupported }

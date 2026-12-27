package link

import (
	"crypto/rand"
	"encoding/base32"
	"strings"
)

func newID() string {
	b := make([]byte, 15)
	rand.Read(b)
	return strings.ToLower(base32.StdEncoding.EncodeToString(b))
}

// Package reqid carries a per-request correlation ID through context.Context.
// It is deliberately tiny and dependency-free so both internal/app (which
// generates the ID) and internal/httpapi (which logs it from internalError)
// can depend on it without either depending on the other.
package reqid

import (
	"context"
	"crypto/rand"
	"encoding/hex"
)

type ctxKey struct{}

// New generates a short opaque request ID: 8 random bytes, hex-encoded.
// Collisions are cheap to tolerate here (it's a debugging aid, not a
// security token), so a read failure just yields the zero ID rather than
// failing the request.
func New() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "0000000000000000"
	}
	return hex.EncodeToString(b)
}

// WithContext returns a copy of ctx carrying id, retrievable via FromContext.
func WithContext(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// FromContext returns the request ID stored by WithContext, or "" if none.
func FromContext(ctx context.Context) string {
	id, _ := ctx.Value(ctxKey{}).(string)
	return id
}

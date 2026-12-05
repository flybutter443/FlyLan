package sdk

import (
	"context"

	"google.golang.org/grpc/metadata"
)

// Caller is who a call is for: User and Role (superadmin, admin or user) for
// a page action run from the console, Plugin for a call another plugin made
// through the kernel. Empty fields were not given, e.g. for kernel calls such
// as events or HTTP routes. Only the kernel can set them, because every call
// it makes carries the runtime secret.
type Caller struct {
	User, Role, Plugin string
}

// CallerFrom reads the caller of the call that ctx belongs to.
func CallerFrom(ctx context.Context) Caller {
	md, _ := metadata.FromIncomingContext(ctx)
	first := func(key string) string {
		if v := md.Get(key); len(v) > 0 {
			return v[0]
		}
		return ""
	}
	return Caller{User: first("flybutter-user"), Role: first("flybutter-role"), Plugin: first("flybutter-caller-plugin")}
}

package sdk

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	pluginv1 "github.com/flybutter443/FlyLan/api/proto/plugin/v1"
)

// TargetMetadataKey names the plugin a brokered call is for.
const TargetMetadataKey = "flybutter-plugin-target"

// CallPlugin invokes a dependency through the kernel. The kernel identifies
// the caller by its runtime secret, refuses plugins its manifest does not
// declare as dependencies, and forwards the call; workers cannot call each
// other's sockets directly. Needs kernel >= 0.6.0.
func CallPlugin(ctx context.Context, pluginID, method string, payload json.RawMessage) (json.RawMessage, error) {
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" || strings.ContainsAny(pluginID, `/\\`) || pluginID == "." || pluginID == ".." {
		return nil, errors.New("invalid dependency plugin id")
	}
	if strings.TrimSpace(method) == "" {
		return nil, errors.New("plugin method is required")
	}
	socket := strings.TrimSpace(PluginEnv("BROKER_SOCKET"))
	if socket == "" {
		return nil, errors.New("FLYBUTTER_PLUGIN_BROKER_SOCKET is not configured (plugin calls need kernel >= 0.6.0)")
	}
	conn, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	client := pluginv1.NewPluginRuntimeClient(conn)
	ctx = metadata.AppendToOutgoingContext(ctx, SecretMetadataKey, hex.EncodeToString(secretFromEnv()), TargetMetadataKey, pluginID)
	// A dependency that is still starting answers Unavailable; anything else
	// (refused, failed in the plugin) is final.
	deadline := time.Now().Add(2 * time.Second)
	for {
		callCtx, cancel := ctx, context.CancelFunc(func() {})
		if _, ok := ctx.Deadline(); !ok {
			callCtx, cancel = context.WithTimeout(ctx, 750*time.Millisecond)
		}
		resp, err := client.Invoke(callCtx, &pluginv1.InvokeRequest{Method: method, Payload: payload})
		cancel()
		if err == nil {
			return resp.GetPayload(), nil
		}
		if status.Code(err) != codes.Unavailable || ctx.Err() != nil || time.Now().After(deadline) {
			return nil, fmt.Errorf("invoke plugin %s.%s: %w", pluginID, method, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

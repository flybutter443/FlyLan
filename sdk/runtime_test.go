package sdk

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	pluginv1 "github.com/flybutter443/FlyLan/api/proto/plugin/v1"
)

type echoHandler struct{}

func (echoHandler) Invoke(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"ok":true}`), nil
}

func serve(t *testing.T, secret []byte) pluginv1.PluginRuntimeClient {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "fbsdk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "p.sock")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &Server{ID: "example.p", Version: "1.0.0", Handler: echoHandler{}, Secret: secret}
	go func() { _ = s.Serve(ctx, sock) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not listen")
		}
		time.Sleep(10 * time.Millisecond)
	}
	conn, err := grpc.NewClient("unix://"+sock, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return pluginv1.NewPluginRuntimeClient(conn)
}

func callCtx(t *testing.T, secret string) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	t.Cleanup(cancel)
	if secret != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, SecretMetadataKey, secret)
	}
	return ctx
}

func TestRPCsRequireTheRuntimeSecret(t *testing.T) {
	secret := []byte("runtime-secret")
	c := serve(t, secret)
	for name, sent := range map[string]string{"no secret": "", "wrong secret": hex.EncodeToString([]byte("guess")), "not hex": "zz"} {
		if _, err := c.Invoke(callCtx(t, sent), &pluginv1.InvokeRequest{Method: "x"}); status.Code(err) != codes.Unauthenticated {
			t.Errorf("Invoke with %s: %v", name, err)
		}
		if _, err := c.Shutdown(callCtx(t, sent), &pluginv1.ShutdownRequest{}); status.Code(err) != codes.Unauthenticated {
			t.Errorf("Shutdown with %s: %v", name, err)
		}
		if _, err := c.Health(callCtx(t, sent), &pluginv1.HealthRequest{}); status.Code(err) != codes.Unauthenticated {
			t.Errorf("Health with %s: %v", name, err)
		}
	}
	if _, err := c.Invoke(callCtx(t, hex.EncodeToString(secret)), &pluginv1.InvokeRequest{Method: "x"}); err != nil {
		t.Fatalf("Invoke with the secret: %v", err)
	}
}

// A worker started without a secret answers nobody, not everybody.
func TestServerWithoutSecretRejectsEveryone(t *testing.T) {
	c := serve(t, nil)
	if _, err := c.Handshake(callCtx(t, ""), &pluginv1.HandshakeRequest{Id: "example.p", Version: "1.0.0", Protocol: "radar.plugin.v1"}); err == nil {
		t.Error("Handshake with an empty secret succeeded")
	}
	if _, err := c.Invoke(callCtx(t, ""), &pluginv1.InvokeRequest{Method: "x"}); status.Code(err) != codes.Unauthenticated {
		t.Errorf("Invoke: %v", err)
	}
}

func TestLoadBootstrapReadsSecretsFromThePipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(`{"SECRET":"abcd","DATABASE_URL":"postgres://plugin@db/x"}`)); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	t.Setenv("DATABASE_URL", "")
	t.Setenv(BootstrapFDEnv, strconv.Itoa(int(r.Fd())))
	secret, err := loadBootstrap()
	if err != nil {
		t.Fatal(err)
	}
	if secret != "abcd" || os.Getenv("DATABASE_URL") != "postgres://plugin@db/x" {
		t.Fatalf("secret=%q DATABASE_URL=%q", secret, os.Getenv("DATABASE_URL"))
	}
	if os.Getenv("SECRET") != "" {
		t.Fatal("the runtime secret was exported to the environment")
	}
	if _, ok := os.LookupEnv(BootstrapFDEnv); ok {
		t.Fatalf("%s is still set", BootstrapFDEnv)
	}
}

func TestLoadBootstrapRejectsABadDescriptor(t *testing.T) {
	for _, v := range []string{"x", "1", "-3"} {
		t.Setenv(BootstrapFDEnv, v)
		if _, err := loadBootstrap(); err == nil {
			t.Errorf("%s=%s accepted", BootstrapFDEnv, v)
		}
	}
}

func TestCallerFromReadsKernelMetadata(t *testing.T) {
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("flybutter-user", "alice", "flybutter-role", "user"))
	if got := CallerFrom(ctx); got != (Caller{User: "alice", Role: "user"}) {
		t.Fatalf("CallerFrom = %+v", got)
	}
	if got := CallerFrom(context.Background()); got != (Caller{}) {
		t.Fatalf("no metadata: %+v", got)
	}
}

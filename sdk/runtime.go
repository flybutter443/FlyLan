// Package sdk contains the tiny runtime used by example and first-party
// workers. It intentionally has no access to center internals.
package sdk

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"os"
	"strings"

	pluginv1 "github.com/flybutter443/FlyLan/api/proto/plugin/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type Handler interface { Invoke(context.Context,string,json.RawMessage)(json.RawMessage,error) }
type Server struct {
	pluginv1.UnimplementedPluginRuntimeServer
	ID, Version string
	Secret []byte
	Handler Handler
	grpc *grpc.Server
	listener net.Listener
}
func NewServer(id,version string,h Handler)*Server{s:=&Server{ID:id,Version:version,Handler:h,Secret:secretFromEnv()};return s}
func secretFromEnv()[]byte{v:=bootstrapSecret;if v==""{v=PluginEnv("SECRET")};b,_:=hex.DecodeString(strings.TrimSpace(v));return b}
func (s *Server) Serve(ctx context.Context,socket string)error{if bootstrapErr!=nil{return bootstrapErr};_ = os.Remove(socket);ln,err:=net.Listen("unix",socket);if err!=nil{return err};_ = os.Chmod(socket,0600);s.listener=ln;s.grpc=grpc.NewServer(grpc.UnaryInterceptor(s.authorize));pluginv1.RegisterPluginRuntimeServer(s.grpc,s);go func(){<-ctx.Done();s.grpc.GracefulStop()}();return s.grpc.Serve(ln)}
func (s *Server) Handshake(ctx context.Context,r *pluginv1.HandshakeRequest)(*pluginv1.HandshakeResponse,error){if len(s.Secret)==0||r.GetId()!=s.ID||r.GetVersion()!=s.Version||r.GetProtocol()!="radar.plugin.v1"||!equal(s.Secret,r.GetSecret()){return nil,errors.New("plugin handshake rejected")};return &pluginv1.HandshakeResponse{Id:s.ID,Version:s.Version,Protocol:"radar.plugin.v1",Secret:s.Secret},nil}
func (s *Server) Health(context.Context,*pluginv1.HealthRequest)(*pluginv1.HealthResponse,error){return &pluginv1.HealthResponse{Healthy:true,Message:"ok"},nil}
func (s *Server) Invoke(ctx context.Context,r *pluginv1.InvokeRequest)(*pluginv1.InvokeResponse,error){if s.Handler==nil{return nil,errors.New("plugin has no invoke handler")};out,err:=s.Handler.Invoke(ctx,r.GetMethod(),json.RawMessage(r.GetPayload()));if err!=nil{return nil,err};return &pluginv1.InvokeResponse{Payload:out},nil}
func (s *Server) Shutdown(context.Context,*pluginv1.ShutdownRequest)(*pluginv1.ShutdownResponse,error){go s.grpc.GracefulStop();return &pluginv1.ShutdownResponse{},nil}
func equal(a,b []byte)bool{return len(a)==len(b)&&subtle.ConstantTimeCompare(a,b)==1}

// SecretMetadataKey carries the runtime secret on every RPC after the
// handshake. Workers share the kernel's user and can open each other's
// sockets, so the socket alone does not say the kernel is calling.
const SecretMetadataKey = "flybutter-plugin-secret"

// authorize rejects every RPC but Handshake (whose request carries the
// secret) unless it presents the runtime secret in metadata.
func (s *Server) authorize(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
	if info.FullMethod != pluginv1.PluginRuntime_Handshake_FullMethodName && !s.fromKernel(ctx) {
		return nil, status.Error(codes.Unauthenticated, "plugin runtime secret required")
	}
	return next(ctx, req)
}

func (s *Server) fromKernel(ctx context.Context) bool {
	md, _ := metadata.FromIncomingContext(ctx)
	vals := md.Get(SecretMetadataKey)
	if len(s.Secret) == 0 || len(vals) != 1 {
		return false
	}
	got, err := hex.DecodeString(vals[0])
	return err == nil && equal(s.Secret, got)
}


// PluginEnv reads a kernel-provided runtime variable. Kernels >= 0.3.0 set
// FLYBUTTER_PLUGIN_<NAME>; older kernels only set RADAR_PLUGIN_<NAME>.
func PluginEnv(name string) string {
	if v, ok := os.LookupEnv("FLYBUTTER_PLUGIN_" + name); ok {
		return v
	}
	return os.Getenv("RADAR_PLUGIN_" + name)
}

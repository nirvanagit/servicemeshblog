package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"

	"golang.org/x/crypto/bcrypt"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	auth "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	envoy_type "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// Config holds the authorization server configuration.
type Config struct {
	// Users maps username to a bcrypt hash of the password (never the plaintext).
	Users map[string]string
	// AllowedPaths are paths that bypass auth. An entry ending in "/" matches that
	// path prefix on a segment boundary; any other entry must match the path exactly.
	AllowedPaths []string
}

// identityHeaders are request headers that carry identity asserted by this server.
// The backend trusts them, so a client must never be able to set them itself.
var identityHeaders = []string{"x-auth-user"}

// dummyHash is compared against when the username is unknown, so that unknown
// users and wrong passwords take roughly the same time.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("dummy-password-for-timing"), bcrypt.DefaultCost)

// isAllowedPath reports whether the request path (which, per the ext_authz proto,
// includes the query string) is a public path. Matching is segment-aware:
// "/health" does not match "/healthz-admin", and "/public/" does not match "/publicadmin".
func isAllowedPath(rawPath string, allowed []string) bool {
	path := rawPath
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	for _, a := range allowed {
		if a == "" {
			continue
		}
		if strings.HasSuffix(a, "/") {
			if strings.HasPrefix(path, a) {
				return true
			}
		} else if path == a {
			return true
		}
	}
	return false
}

// AuthServer implements the Envoy ext_authz gRPC service.
type AuthServer struct {
	auth.UnimplementedAuthorizationServer
	config Config
}

// Check is called by Envoy for every request that matches the AuthorizationPolicy.
func (s *AuthServer) Check(_ context.Context, req *auth.CheckRequest) (*auth.CheckResponse, error) {
	httpReq := req.GetAttributes().GetRequest().GetHttp()
	path := httpReq.GetPath()
	method := httpReq.GetMethod()
	headers := httpReq.GetHeaders()

	log.Printf("[ext-authz] %s %s", method, path)

	// Allow health checks and public paths (exact or segment-aware prefix match)
	if isAllowedPath(path, s.config.AllowedPaths) {
		return allowResponse("allowed-path"), nil
	}

	// Extract Authorization header
	authHeader, exists := headers["authorization"]
	if !exists {
		log.Printf("[ext-authz] DENIED: no authorization header for %s %s", method, path)
		return deniedResponse(401, "Authorization header required"), nil
	}

	// Only Basic auth supported
	if !strings.HasPrefix(authHeader, "Basic ") {
		log.Printf("[ext-authz] DENIED: unsupported auth scheme for %s %s", method, path)
		return deniedResponse(401, "Only Basic auth is supported"), nil
	}

	username, password, ok := parseBasicAuth(authHeader)
	if !ok {
		log.Printf("[ext-authz] DENIED: malformed basic auth for %s %s", method, path)
		return deniedResponse(401, "Malformed Basic auth header"), nil
	}

	// Validate credentials against the stored bcrypt hash. bcrypt's comparison is
	// constant-time; unknown users are checked against a dummy hash to avoid a
	// username-enumeration timing signal.
	hash, userExists := s.config.Users[username]
	if !userExists {
		hash = string(dummyHash)
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil || !userExists {
		log.Printf("[ext-authz] DENIED: invalid credentials for user=%s on %s %s", username, method, path)
		return deniedResponse(403, "Invalid credentials"), nil
	}

	log.Printf("[ext-authz] ALLOWED: user=%s on %s %s", username, method, path)

	// Allowed — inject upstream headers with user identity. In OkHttpResponse the
	// HeaderValueOption append flag defaults to false, so this OVERWRITES any
	// x-auth-user header the client sent.
	return &auth.CheckResponse{
		Status: &status.Status{Code: int32(codes.OK)},
		HttpResponse: &auth.CheckResponse_OkResponse{
			OkResponse: &auth.OkHttpResponse{
				Headers: []*core.HeaderValueOption{
					{
						Header: &core.HeaderValue{Key: "x-auth-user", Value: username},
					},
					{
						Header: &core.HeaderValue{Key: "x-auth-decision", Value: "allowed"},
					},
				},
			},
		},
	}, nil
}

// allowResponse allows an unauthenticated request (public path). It strips any
// client-supplied identity headers so the backend can't be fooled into trusting them.
func allowResponse(reason string) *auth.CheckResponse {
	return &auth.CheckResponse{
		Status: &status.Status{Code: int32(codes.OK)},
		HttpResponse: &auth.CheckResponse_OkResponse{
			OkResponse: &auth.OkHttpResponse{
				HeadersToRemove: identityHeaders,
				Headers: []*core.HeaderValueOption{
					{
						Header: &core.HeaderValue{Key: "x-auth-decision", Value: reason},
					},
				},
			},
		},
	}
}

func deniedResponse(httpStatus int, message string) *auth.CheckResponse {
	return &auth.CheckResponse{
		Status: &status.Status{Code: int32(codes.PermissionDenied)},
		HttpResponse: &auth.CheckResponse_DeniedResponse{
			DeniedResponse: &auth.DeniedHttpResponse{
				Status: &envoy_type.HttpStatus{
					Code: envoy_type.StatusCode(httpStatus),
				},
				Headers: []*core.HeaderValueOption{
					{
						Header: &core.HeaderValue{Key: "x-auth-decision", Value: "denied"},
					},
					{
						Header: &core.HeaderValue{Key: "content-type", Value: "application/json"},
					},
				},
				Body: fmt.Sprintf(`{"error": "%s"}`, message),
			},
		},
	}
}

func parseBasicAuth(header string) (string, string, bool) {
	encoded := strings.TrimPrefix(header, "Basic ")
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", "", false
	}
	parts := strings.SplitN(string(decoded), ":", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func startHealthServer(port string) {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
	})
	log.Printf("[ext-authz] Health server listening on :%s", port)
	if err := http.ListenAndServe(":"+port, mux); err != nil {
		log.Fatalf("Health server failed: %v", err)
	}
}

// hashPassword reads a password from stdin and prints its bcrypt hash, for use in USERS_JSON:
//
//	echo -n 's3cret' | ext-authz-server hash-password
func hashPassword() {
	pw, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && pw == "" {
		log.Fatalf("read password from stdin: %v", err)
	}
	h, err := bcrypt.GenerateFromPassword([]byte(strings.TrimRight(pw, "\r\n")), bcrypt.DefaultCost)
	if err != nil {
		log.Fatalf("hash password: %v", err)
	}
	fmt.Println(string(h))
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "hash-password" {
		hashPassword()
		return
	}

	grpcPort := getEnv("GRPC_PORT", "9001")
	healthPort := getEnv("HEALTH_PORT", "8080")

	config := Config{
		AllowedPaths: strings.Split(getEnv("ALLOWED_PATHS", "/healthz,/readyz,/public/"), ","),
	}

	// USERS_JSON maps username -> bcrypt hash, e.g. {"admin":"$2a$10$..."}.
	// There is deliberately no default: refuse to start without credentials.
	usersJSON, ok := os.LookupEnv("USERS_JSON")
	if !ok {
		log.Fatalf("USERS_JSON is required (map of username to bcrypt hash)")
	}
	if err := json.Unmarshal([]byte(usersJSON), &config.Users); err != nil {
		log.Fatalf("Failed to parse USERS_JSON: %v", err)
	}
	for user, hash := range config.Users {
		if _, err := bcrypt.Cost([]byte(hash)); err != nil {
			log.Fatalf("USERS_JSON entry for %q is not a bcrypt hash: %v", user, err)
		}
	}

	log.Printf("[ext-authz] Loaded %d users, allowed paths: %v", len(config.Users), config.AllowedPaths)

	// Health server in background
	go startHealthServer(healthPort)

	// gRPC ext_authz server
	listener, err := net.Listen("tcp", ":"+grpcPort)
	if err != nil {
		log.Fatalf("Failed to listen on port %s: %v", grpcPort, err)
	}

	grpcServer := grpc.NewServer()
	auth.RegisterAuthorizationServer(grpcServer, &AuthServer{config: config})

	log.Printf("[ext-authz] gRPC server listening on :%s", grpcPort)
	if err := grpcServer.Serve(listener); err != nil {
		log.Fatalf("gRPC server failed: %v", err)
	}
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return fallback
}

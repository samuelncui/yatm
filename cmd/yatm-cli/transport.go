package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const maxHTTPErrorSize = 64 << 10

// The texts for a server that a command cannot use, whichever transport met it.
const (
	unreachableText = "The command cannot reach the YATM server. Make sure that the service runs, then check --server."
	loginText       = "The server did not accept the login. Check --basic-user and --basic-password-file."
)

type basicAuthTransport struct {
	base     http.RoundTripper
	user     string
	password string
}

type statusOutput struct {
	HTTP    bool `json:"http"`
	GRPCWeb bool `json:"grpc_web"`
}

type fileOutput struct {
	Output string `json:"output"`
	Bytes  int64  `json:"bytes,string"`
}

func (t *basicAuthTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	// Clone the request so authentication remains local to this transport adapter.
	cloned := request.Clone(request.Context())
	cloned.Header = request.Header.Clone()
	cloned.SetBasicAuth(t.user, t.password)
	return t.base.RoundTrip(cloned)
}

func (r *runtime) prepare() error {
	// Validate connection settings before reading credentials or creating a client.
	if r.timeout() < 0 {
		return usageError(fmt.Errorf("timeout must not be negative, timeout=%s", r.timeout()))
	}
	parsed, err := url.Parse(strings.TrimSpace(r.options.Server))
	if err != nil {
		return usageError(fmt.Errorf("parse server URL failed, %w", err))
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return usageError(fmt.Errorf("server URL scheme must be http or https, scheme=%q", parsed.Scheme))
	}
	if parsed.Host == "" {
		return usageError(fmt.Errorf("server URL host is empty"))
	}
	if parsed.User != nil {
		return usageError(fmt.Errorf("server URL must not contain credentials"))
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return usageError(fmt.Errorf("server URL must not contain a query or fragment"))
	}
	r.baseURL = strings.TrimRight(parsed.String(), "/")

	// Resolve the optional Basic Auth pair exactly once for this command invocation.
	transport := http.RoundTripper(http.DefaultTransport)
	user := strings.TrimSpace(r.options.BasicUser)
	passwordFile := strings.TrimSpace(r.options.BasicPasswordFile)
	if (user == "") != (passwordFile == "") {
		return usageError(fmt.Errorf("basic-user and basic-password-file must be specified together"))
	}
	if user != "" {
		password, err := os.ReadFile(passwordFile)
		if err != nil {
			return runtimeError("io", fmt.Errorf("read Basic Auth password failed, path=%q, %w", passwordFile, err))
		}
		transport = &basicAuthTransport{
			base: transport, user: user, password: strings.TrimRight(string(password), "\r\n"),
		}
	}
	r.httpClient = &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return nil
}

func (r *runtime) context() (context.Context, context.CancelFunc) {
	return r.contextAtLeast(0)
}

// deviceTimeout covers a Tape device inspection that loads a cartridge before reading it.
const deviceTimeout = 10 * time.Minute

// deviceContext gives commands that inspect a Tape device at least deviceTimeout.
func (r *runtime) deviceContext() (context.Context, context.CancelFunc) {
	return r.contextAtLeast(deviceTimeout)
}

func (r *runtime) contextAtLeast(minimum time.Duration) (context.Context, context.CancelFunc) {
	if r.timeout() == 0 {
		return context.Background(), func() {}
	}
	return context.WithTimeout(context.Background(), max(r.timeout(), minimum))
}

// defaultTimeout bounds a request when --timeout is unset.
const defaultTimeout = 30 * time.Second

func (r *runtime) timeout() time.Duration {
	if r.options.Timeout == nil {
		return defaultTimeout
	}
	return *r.options.Timeout
}

// writeContext lets a write wait until the server finishes it unless --timeout is set. The server
// runs an accepted write to completion either way, so a deadline only stops this command waiting.
func (r *runtime) writeContext(ctx context.Context, method string) context.Context {
	if !entity.WriteMethods[method] || r.options.Timeout != nil {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// writeError tells the caller that the server goes on with a write the command stopped waiting for:
// ctx, the context the call ran on, passed its deadline and the call ended with that error. Any other
// error is the write's own result.
func writeError(ctx context.Context, method string, err error) error {
	if !entity.WriteMethods[method] || !errors.Is(ctx.Err(), context.DeadlineExceeded) || connect.CodeOf(err) != connect.CodeDeadlineExceeded {
		return err
	}
	return usertext.With(fmt.Errorf("%w; the server finishes the write, check its result before repeating it", err), "The command stopped waiting, but the server continues the change. Check the result before you repeat it.")
}

// rpcError reports a failed call under its Connect code. The server owns request validation, so its
// rejection is a usage error like a local one.
func rpcError(err error) error {
	code := connect.CodeOf(err)
	if code == connect.CodeInvalidArgument {
		return &commandError{code: code.String(), exit: exitUsage, err: err}
	}
	return runtimeError(code.String(), err)
}

// waitContext lifts the default deadline from a command that must not be cut off at it; a deadline
// set with --timeout stays.
func (r *runtime) waitContext(ctx context.Context) context.Context {
	if r.options.Timeout != nil {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

func (r *runtime) rpcURL(method string) string {
	return r.baseURL + "/services" + method
}

func (r *runtime) httpURL(path string) string {
	return r.baseURL + "/files" + path
}

// received gives an error of the service its user text back, so that the text comes before the whole chain.
func received(err error) error {
	var failure *connect.Error
	if !connect.IsWireError(err) || !errors.As(err, &failure) {
		return err
	}
	return connect.NewError(failure.Code(), usertext.Received(failure.Message()))
}

func callRPC[Request, Reply any](
	ctx context.Context,
	commandRuntime *runtime,
	method string,
	request *Request,
) (*Reply, error) {
	// Use Connect's concrete gRPC-Web adapter for one existing unary procedure.
	client := connect.NewClient[Request, Reply](
		commandRuntime.httpClient,
		commandRuntime.rpcURL(method),
		connect.WithGRPCWeb(),
	)
	ctx = commandRuntime.writeContext(ctx, method)
	response, err := client.CallUnary(ctx, connect.NewRequest(request))
	if err != nil {
		err = fmt.Errorf("call RPC failed, method=%q, %w", method, writeError(ctx, method, received(err)))
		var network *net.OpError
		if errors.As(err, &network) && network.Op == "dial" {
			err = usertext.With(err, unreachableText)
		}
		if connect.CodeOf(err) == connect.CodeUnauthenticated {
			err = usertext.With(err, loginText)
		}
		return nil, rpcError(err)
	}
	return response.Msg, nil
}

func (r *runtime) request(
	ctx context.Context,
	method, path string,
	body io.Reader,
) (*http.Response, error) {
	// Build one authenticated HTTP transfer request against the configured server.
	request, err := http.NewRequestWithContext(ctx, method, r.httpURL(path), body)
	if err != nil {
		return nil, runtimeError("http", fmt.Errorf("create HTTP request failed, %w", err))
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/x-ndjson")
	}
	response, err := r.httpClient.Do(request)
	if err != nil {
		code := "http"
		if errors.Is(err, context.DeadlineExceeded) {
			code = "deadline_exceeded"
		} else if errors.Is(err, context.Canceled) {
			code = "canceled"
		}
		err = fmt.Errorf("perform HTTP request failed, %w", err)
		var network *net.OpError
		if errors.As(err, &network) && network.Op == "dial" {
			err = usertext.With(err, unreachableText)
		}
		return nil, runtimeError(code, err)
	}
	if response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
		return response, nil
	}

	// Bound error decoding while retaining a useful reverse-proxy or YATM reason.
	defer response.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(response.Body, maxHTTPErrorSize))
	if readErr != nil {
		return nil, runtimeError(
			fmt.Sprintf("http_%d", response.StatusCode),
			fmt.Errorf("HTTP request returned %s and its error body could not be read, %w", response.Status, readErr),
		)
	}
	message := strings.TrimSpace(string(data))
	var reason struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(data, &reason) == nil && reason.Reason != "" {
		message = reason.Reason
	}
	if message == "" {
		message = response.Status
	}
	err = fmt.Errorf("HTTP request returned %s, %w", response.Status, usertext.Received(message))
	if response.StatusCode == http.StatusUnauthorized {
		err = usertext.With(err, loginText)
	}
	return nil, runtimeError(fmt.Sprintf("http_%d", response.StatusCode), err)
}

func (r *runtime) checkStatus(ctx context.Context) error {
	// Verify the public HTTP path and validate its health payload.
	response, err := r.request(ctx, http.MethodGet, "/ping", nil)
	if err != nil {
		return err
	}
	var ping struct {
		Result string `json:"result"`
	}
	decodeErr := json.NewDecoder(response.Body).Decode(&ping)
	closeErr := response.Body.Close()
	if decodeErr != nil || closeErr != nil {
		return runtimeError("http", fmt.Errorf("read HTTP health response failed, %w", errors.Join(decodeErr, closeErr)))
	}
	if ping.Result != "pong" {
		return runtimeError("http", fmt.Errorf("unexpected HTTP health result, result=%q", ping.Result))
	}

	// Verify the gRPC-Web path through a bounded, read-only catalog request.
	limit := int64(1)
	_, err = callRPC[entity.ListJobsRequest, entity.ListJobsResponse](
		ctx,
		r,
		entity.JobService_List_FullMethodName,
		&entity.ListJobsRequest{Filter: &entity.JobFilter{Limit: &limit}},
	)
	return err
}

func writeProto(output io.Writer, message proto.Message) error {
	// Emit one compact ProtoJSON document with stable protobuf field names.
	data, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(message)
	if err != nil {
		return runtimeError("internal", fmt.Errorf("encode protobuf output failed, %w", err))
	}
	data = append(data, '\n')
	if _, err := output.Write(data); err != nil {
		return runtimeError("io", fmt.Errorf("write command output failed, %w", err))
	}
	return nil
}

func writeJSON(output io.Writer, value any) error {
	if err := json.NewEncoder(output).Encode(value); err != nil {
		return runtimeError("io", fmt.Errorf("write command output failed, %w", err))
	}
	return nil
}

func (r *runtime) saveLibraryExport(ctx context.Context, output string) error {
	// Reserve the local target semantics before starting a potentially large transfer.
	if output == "-" {
		return usageError(fmt.Errorf("export output must be a file path"))
	}
	if _, err := os.Lstat(output); err == nil {
		return safetyError(usertext.With(fmt.Errorf("output already exists, path=%q", output), "The output file already exists. Give another path to --output."))
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return runtimeError("io", fmt.Errorf("inspect output path failed, path=%q, %w", output, err))
	}

	// Open the remote response only after the local destination is available.
	response, err := r.request(ctx, http.MethodGet, "/library/_export", nil)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	// Stream into the destination directory and publish only the complete response.
	directory := filepath.Dir(output)
	file, err := os.CreateTemp(directory, ".yatm-export-*")
	if err != nil {
		return runtimeError("io", fmt.Errorf("create temporary output failed, path=%q, %w", output, err))
	}
	temporary := file.Name()
	defer os.Remove(temporary)
	written, copyErr := io.Copy(file, response.Body)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(copyErr, syncErr, closeErr); err != nil {
		return runtimeError("io", fmt.Errorf("write Library export failed, path=%q, %w", output, err))
	}
	if err := os.Link(temporary, output); err != nil {
		return runtimeError("io", fmt.Errorf("publish Library export failed, path=%q, %w", output, err))
	}
	return writeJSON(r.stdout, fileOutput{Output: output, Bytes: written})
}

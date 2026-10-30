// Licensed to Elasticsearch B.V. under one or more contributor
// license agreements. See the NOTICE file distributed with
// this work for additional information regarding copyright
// ownership. Elasticsearch B.V. licenses this file to you under
// the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package gmux_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	pb "google.golang.org/grpc/examples/helloworld/helloworld"

	"github.com/elastic/gmux"
)

func TestServerHTTPRequest(t *testing.T) {
	test := func(t *testing.T, forceAttemptHTTP2 bool, expectedProtoMajor int) {
		var protoMajor int
		var handledHTTP bool
		srv, _ := startConfiguredServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			protoMajor = r.ProtoMajor
			handledHTTP = true
		}))

		client := srv.Client()
		clientTransport := client.Transport.(*http.Transport)
		clientTransport.ForceAttemptHTTP2 = forceAttemptHTTP2

		resp, err := client.Get(srv.URL)
		require.NoError(t, err)
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()

		assert.True(t, handledHTTP)
		assert.Equal(t, expectedProtoMajor, protoMajor)
	}
	t.Run("http/1", func(t *testing.T) { test(t, false, 1) })
	t.Run("http/2", func(t *testing.T) { test(t, true, 2) })
}

func TestServerHTTPRequestTLS(t *testing.T) {
	var rTLS *tls.ConnectionState
	srv, _ := startConfiguredServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rTLS = r.TLS
	}))

	client := srv.Client()
	resp, err := client.Get(srv.URL)
	require.NoError(t, err)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	assert.NotNil(t, rTLS)
}

func TestServerGRPCListener(t *testing.T) {
	var handledHTTP bool
	srv, grpcListener := startConfiguredServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handledHTTP = true
	}))
	assert.NotNil(t, grpcListener)

	var g errgroup.Group
	defer func() {
		assert.NoError(t, g.Wait())
	}()

	grpcServer := grpc.NewServer()
	pb.RegisterGreeterServer(grpcServer, &greeterServer{})
	g.Go(func() error { return grpcServer.Serve(grpcListener) })
	defer grpcServer.Stop()

	grpcClient := getGRPCClient(t, srv)
	greeterClient := pb.NewGreeterClient(grpcClient)
	reply, err := greeterClient.SayHello(context.Background(), &pb.HelloRequest{Name: "world"})
	assert.NoError(t, err)
	assert.Equal(t, "Hello, world!", reply.Message)
	assert.NoError(t, grpcClient.Close())

	require.False(t, handledHTTP)
}

func TestShutdownListenerClosed(t *testing.T) {
	srv, grpcListener := startConfiguredServer(t, nil)

	srv.Config.Shutdown(context.Background())
	conn, err := grpcListener.Accept()
	assert.EqualError(t, err, "listener closed")
	assert.Nil(t, conn)
}

func TestShutdownGRPCServerBeforeHTTPServer(t *testing.T) {
	// Although it is recommended to shutdown HTTP server before GRPC server,
	// make sure it does not panic when they are closed in reversed order.

	srv, grpcListener := startConfiguredServer(t, nil)
	assert.NotNil(t, grpcListener)

	var g errgroup.Group

	grpcServer := grpc.NewServer()
	pb.RegisterGreeterServer(grpcServer, &greeterServer{})
	g.Go(func() error { return grpcServer.Serve(grpcListener) })

	grpcClient := getGRPCClient(t, srv)
	greeterClient := pb.NewGreeterClient(grpcClient)
	_, err := greeterClient.SayHello(context.Background(), &pb.HelloRequest{Name: "world"})
	assert.NoError(t, err)
	assert.NoError(t, grpcClient.Close())

	// Stop grpc server first.
	grpcServer.GracefulStop()

	grpcClient = getGRPCClient(t, srv)
	greeterClient = pb.NewGreeterClient(grpcClient)
	_, err = greeterClient.SayHello(context.Background(), &pb.HelloRequest{Name: "world"})
	assert.EqualError(t, err, "rpc error: code = Unavailable desc = error reading from server: EOF")
	assert.NoError(t, grpcClient.Close())

	// Then stop http server.
	err = srv.Config.Shutdown(context.Background())
	assert.NoError(t, err)

	assert.NoError(t, g.Wait())
}

func TestShutdownGracefulHTTP2(t *testing.T) {
	// Shutdown of the HTTP server must send GOAWAY to HTTP/2 connections
	// handled by gmux, and wait for in-flight requests to complete.
	started := make(chan struct{})
	release := make(chan struct{})
	srv, _ := startConfiguredServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		io.WriteString(w, "done")
	}))

	type result struct {
		resp *http.Response
		body string
		err  error
	}
	results := make(chan result, 1)
	go func() {
		resp, err := srv.Client().Get(srv.URL)
		if err != nil {
			results <- result{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		results <- result{resp: resp, body: string(body), err: err}
	}()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for request to start")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- srv.Config.Shutdown(ctx) }()

	// Shutdown must not complete while the request is in flight.
	select {
	case err := <-shutdownDone:
		t.Fatalf("Shutdown returned (%v) before in-flight request completed", err)
	case <-time.After(200 * time.Millisecond):
	}

	close(release)
	select {
	case res := <-results:
		require.NoError(t, res.err)
		assert.Equal(t, http.StatusOK, res.resp.StatusCode)
		assert.Equal(t, 2, res.resp.ProtoMajor, "expected request to be served over HTTP/2")
		assert.Equal(t, "done", res.body)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for response")
	}
	select {
	case err := <-shutdownDone:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for Shutdown")
	}
}

func TestGRPCInsecure(t *testing.T) {
	var handledHTTP bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handledHTTP = true
	})
	srv, grpcListener := newConfiguredServer(t, handler)
	srv.EnableHTTP2 = false
	srv.Start()

	var g errgroup.Group
	defer func() {
		assert.NoError(t, g.Wait())
	}()

	grpcServer := grpc.NewServer()
	pb.RegisterGreeterServer(grpcServer, &greeterServer{})
	g.Go(func() error { return grpcServer.Serve(grpcListener) })
	defer grpcServer.Stop()

	grpcClient, err := grpc.Dial(srv.Listener.Addr().String(), grpc.WithInsecure())
	require.NoError(t, err)
	greeterClient := pb.NewGreeterClient(grpcClient)
	reply, err := greeterClient.SayHello(context.Background(), &pb.HelloRequest{Name: "world"})
	require.NoError(t, err)
	assert.Equal(t, "Hello, world!", reply.Message)
	assert.NoError(t, grpcClient.Close())
	require.False(t, handledHTTP)

	// Non-gRPC requests go through to the configured net/http.Handler.
	resp, err := srv.Client().Get(srv.URL)
	require.NoError(t, err)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	require.True(t, handledHTTP)
}

func BenchmarkGRPCWithTLS(b *testing.B) {
	srv, muxedGRPCListener := startConfiguredServer(b, nil)
	directGRPCListener, err := tls.Listen("tcp", "localhost:0", srv.TLS)
	require.NoError(b, err)
	defer directGRPCListener.Close()

	var g errgroup.Group
	defer func() {
		assert.NoError(b, g.Wait())
	}()

	grpcServer := grpc.NewServer()
	pb.RegisterGreeterServer(grpcServer, &greeterServer{})
	g.Go(func() error { return grpcServer.Serve(muxedGRPCListener) })
	g.Go(func() error { return grpcServer.Serve(directGRPCListener) })
	defer grpcServer.Stop()

	clientTLSConfig := srv.Client().Transport.(*http.Transport).TLSClientConfig
	dial := func(b *testing.B, lis net.Listener, opts ...grpc.DialOption) *grpc.ClientConn {
		opts = append(opts, grpc.WithTransportCredentials(credentials.NewTLS(clientTLSConfig)))
		client, err := grpc.Dial(lis.Addr().String(), opts...)
		if err != nil {
			b.Fatal(err)
		}
		return client
	}
	benchmarkGRPC(b, dial, directGRPCListener, srv.Listener)
}

func BenchmarkGRPCInsecure(b *testing.B) {
	srv, muxedGRPCListener := newConfiguredServer(b, nil)
	srv.EnableHTTP2 = false
	srv.Start()

	directGRPCListener, err := net.Listen("tcp", "localhost:0")
	require.NoError(b, err)
	defer directGRPCListener.Close()

	var g errgroup.Group
	defer func() {
		assert.NoError(b, g.Wait())
	}()

	grpcServer := grpc.NewServer()
	pb.RegisterGreeterServer(grpcServer, &greeterServer{})
	g.Go(func() error { return grpcServer.Serve(muxedGRPCListener) })
	g.Go(func() error { return grpcServer.Serve(directGRPCListener) })
	defer grpcServer.Stop()

	dial := func(b *testing.B, lis net.Listener, opts ...grpc.DialOption) *grpc.ClientConn {
		opts = append(opts, grpc.WithInsecure())
		client, err := grpc.Dial(lis.Addr().String(), opts...)
		if err != nil {
			b.Fatal(err)
		}
		return client
	}
	benchmarkGRPC(b, dial, directGRPCListener, srv.Listener)
}

func benchmarkGRPC(b *testing.B, dial dialFunc, directListener, muxedListener net.Listener) {
	b.Run("longrunning", func(b *testing.B) {
		directClient := dial(b, directListener)
		b.Cleanup(func() { directClient.Close() })
		muxedClient := dial(b, muxedListener)
		b.Cleanup(func() { muxedClient.Close() })
		bench := func(b *testing.B, grpcClient *grpc.ClientConn) {
			greeterClient := pb.NewGreeterClient(grpcClient)
			req := &pb.HelloRequest{Name: "world"}
			for i := 0; i < b.N; i++ {
				_, err := greeterClient.SayHello(context.Background(), req)
				if err != nil {
					b.Error(err)
				}
			}
		}
		b.Run("direct", func(b *testing.B) {
			bench(b, directClient)
		})
		b.Run("muxed", func(b *testing.B) {
			bench(b, muxedClient)
		})
	})
	b.Run("shortlived", func(b *testing.B) {
		bench := func(b *testing.B, lis net.Listener) {
			for i := 0; i < b.N; i++ {
				client := dial(b, lis)
				greeterClient := pb.NewGreeterClient(client)
				req := &pb.HelloRequest{Name: "world"}
				_, err := greeterClient.SayHello(context.Background(), req)
				if err != nil {
					b.Error(err)
				}
				client.Close()
			}
		}
		b.Run("direct", func(b *testing.B) {
			bench(b, directListener)
		})
		b.Run("muxed", func(b *testing.B) {
			bench(b, muxedListener)
		})
	})
}

type dialFunc func(b *testing.B, lis net.Listener, opts ...grpc.DialOption) *grpc.ClientConn

func startConfiguredServer(t testing.TB, handler http.Handler) (srv *httptest.Server, grpcListener net.Listener) {
	t.Helper()
	srv, grpcListener = newConfiguredServer(t, handler)
	srv.StartTLS()
	return srv, grpcListener
}

func newConfiguredServer(t testing.TB, handler http.Handler) (srv *httptest.Server, grpcListener net.Listener) {
	t.Helper()
	srv = httptest.NewUnstartedServer(handler)
	grpcListener, err := gmux.ConfigureServer(srv.Config, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.EnableHTTP2 = true
	t.Cleanup(srv.Close)
	return srv, grpcListener
}

type greeterServer struct {
	pb.UnimplementedGreeterServer
}

func (s *greeterServer) SayHello(ctx context.Context, req *pb.HelloRequest) (*pb.HelloReply, error) {
	return &pb.HelloReply{Message: fmt.Sprintf("Hello, %s!", req.Name)}, nil
}

func getGRPCClient(t *testing.T, srv *httptest.Server) *grpc.ClientConn {
	srvURL, err := url.Parse(srv.URL)
	require.NoError(t, err)

	clientTLSConfig := srv.Client().Transport.(*http.Transport).TLSClientConfig
	grpcClient, err := grpc.Dial(srvURL.Host, grpc.WithTransportCredentials(credentials.NewTLS(clientTLSConfig)))
	require.NoError(t, err)
	return grpcClient
}

func TestConfigureServerHTTP2Config(t *testing.T) {
	conf := &http2.Server{
		MaxConcurrentStreams:         7,
		MaxDecoderHeaderTableSize:    1 << 10,
		MaxEncoderHeaderTableSize:    2 << 10,
		MaxReadFrameSize:             1 << 20,
		MaxUploadBufferPerConnection: 1 << 20,
		MaxUploadBufferPerStream:     1 << 18,
		ReadIdleTimeout:              3 * time.Second,
		PingTimeout:                  4 * time.Second,
		WriteByteTimeout:             5 * time.Second,
		PermitProhibitedCipherSuites: true,
		CountError:                   func(string) {},
	}
	srv := &http.Server{}
	_, err := gmux.ConfigureServer(srv, conf)
	require.NoError(t, err)

	got := srv.HTTP2
	require.NotNil(t, got)
	assert.Equal(t, 7, got.MaxConcurrentStreams)
	assert.Equal(t, 1<<10, got.MaxDecoderHeaderTableSize)
	assert.Equal(t, 2<<10, got.MaxEncoderHeaderTableSize)
	assert.Equal(t, 1<<20, got.MaxReadFrameSize)
	assert.Equal(t, 1<<20, got.MaxReceiveBufferPerConnection)
	assert.Equal(t, 1<<18, got.MaxReceiveBufferPerStream)
	assert.Equal(t, 3*time.Second, got.SendPingTimeout)
	assert.Equal(t, 4*time.Second, got.PingTimeout)
	assert.Equal(t, 5*time.Second, got.WriteByteTimeout)
	assert.True(t, got.PermitProhibitedCipherSuites)
	assert.NotNil(t, got.CountError)
}

func TestConfigureServerHTTP2ConfigPrecedence(t *testing.T) {
	base := &http.HTTP2Config{MaxConcurrentStreams: 10, MaxReadFrameSize: 1 << 16, PingTimeout: time.Second}
	srv := &http.Server{HTTP2: base}
	_, err := gmux.ConfigureServer(srv, &http2.Server{MaxConcurrentStreams: 7})
	require.NoError(t, err)

	assert.Equal(t, 7, srv.HTTP2.MaxConcurrentStreams, "a setting in conf overrides srv.HTTP2")
	assert.Equal(t, 1<<16, srv.HTTP2.MaxReadFrameSize, "a setting not in conf keeps its srv.HTTP2 value")
	assert.Equal(t, time.Second, srv.HTTP2.PingTimeout, "a setting not in conf keeps its srv.HTTP2 value")
	assert.Equal(t, 10, base.MaxConcurrentStreams, "the caller's HTTP2Config must not be modified")
}

func TestConfigureServerNilConfLeavesHTTP2Config(t *testing.T) {
	srv := &http.Server{}
	_, err := gmux.ConfigureServer(srv, nil)
	require.NoError(t, err)
	assert.Nil(t, srv.HTTP2)
}

func TestConfigureServerRejectsHTTP2AlreadyConfigured(t *testing.T) {
	srv := &http.Server{}
	require.NoError(t, http2.ConfigureServer(srv, nil))
	_, err := gmux.ConfigureServer(srv, nil)
	require.Error(t, err)
}

func TestGeneralOptionsHandler(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("disabled=%v", disabled), func(t *testing.T) {
			var called atomic.Bool
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				called.Store(true)
			}))
			srv.Config.DisableGeneralOptionsHandler = disabled
			_, err := gmux.ConfigureServer(srv.Config, nil)
			require.NoError(t, err)
			srv.EnableHTTP2 = true
			srv.StartTLS()
			t.Cleanup(srv.Close)

			req, err := http.NewRequest(http.MethodOptions, srv.URL, nil)
			require.NoError(t, err)
			req.URL.Path = "*"
			resp, err := srv.Client().Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, 2, resp.ProtoMajor, "expected request to be served over HTTP/2")
			assert.Equal(t, disabled, called.Load(), "handler called")
		})
	}
}

func TestHTTP2IdleTimeout(t *testing.T) {
	const idleTimeout = 100 * time.Millisecond
	for name, test := range map[string]struct {
		srvIdleTimeout time.Duration
		conf           *http2.Server
	}{
		"srv.IdleTimeout":  {idleTimeout, nil},
		"conf.IdleTimeout": {time.Minute, &http2.Server{IdleTimeout: idleTimeout}},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(okHandler))
			srv.Config.IdleTimeout = test.srvIdleTimeout
			_, err := gmux.ConfigureServer(srv.Config, test.conf)
			require.NoError(t, err)
			assert.Equal(t, test.srvIdleTimeout, srv.Config.IdleTimeout, "srv.IdleTimeout must not be modified")
			srv.EnableHTTP2 = true
			srv.StartTLS()
			t.Cleanup(srv.Close)

			// The server sends GOAWAY once the connection has been idle for
			// the timeout.
			client := dialRawH2(t, srv)
			client.get()
			require.Equal(t, "200", client.awaitResponse())
			assert.Equal(t, http2.ErrCodeNo, client.awaitGoAway())
		})
	}
}

func okHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("content-type", "text/plain")
	_, _ = io.WriteString(w, "ok")
}

// rawH2Client is a minimal HTTP/2 client that exposes the frames it receives.
type rawH2Client struct {
	t    *testing.T
	conn *tls.Conn
	fr   *http2.Framer
	host string

	goAway *http2.ErrCode // set once the server has sent GOAWAY
}

// dialRawH2 connects to srv and sends the client preface and SETTINGS.
func dialRawH2(t *testing.T, srv *httptest.Server) *rawH2Client {
	t.Helper()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	cfg := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	cfg.NextProtos = []string{http2.NextProtoTLS}
	conn, err := tls.Dial("tcp", u.Host, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })

	_, err = io.WriteString(conn, http2.ClientPreface)
	require.NoError(t, err)
	fr := http2.NewFramer(conn, conn)
	require.NoError(t, fr.WriteSettings())
	return &rawH2Client{t: t, conn: conn, fr: fr, host: u.Host}
}

// get sends a GET request on stream 1.
func (c *rawH2Client) get() {
	c.t.Helper()
	var hbuf bytes.Buffer
	enc := hpack.NewEncoder(&hbuf)
	for _, hf := range []hpack.HeaderField{
		{Name: ":method", Value: "GET"}, {Name: ":scheme", Value: "https"},
		{Name: ":authority", Value: c.host}, {Name: ":path", Value: "/"},
	} {
		require.NoError(c.t, enc.WriteField(hf))
	}
	require.NoError(c.t, c.fr.WriteHeaders(http2.HeadersFrameParam{
		StreamID: 1, BlockFragment: hbuf.Bytes(), EndStream: true, EndHeaders: true,
	}))
}

// next returns the next frame sent by the server, acknowledging its SETTINGS.
func (c *rawH2Client) next() http2.Frame {
	c.t.Helper()
	require.NoError(c.t, c.conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	f, err := c.fr.ReadFrame()
	require.NoError(c.t, err)
	if sf, ok := f.(*http2.SettingsFrame); ok && !sf.IsAck() {
		require.NoError(c.t, c.fr.WriteSettingsAck())
	}
	if ga, ok := f.(*http2.GoAwayFrame); ok {
		c.goAway = &ga.ErrCode
	}
	return f
}

// awaitResponse reads until the response on stream 1 is complete, and
// returns its status.
func (c *rawH2Client) awaitResponse() (status string) {
	c.t.Helper()
	for {
		switch f := c.next().(type) {
		case *http2.HeadersFrame:
			fields, err := hpack.NewDecoder(4096, nil).DecodeFull(f.HeaderBlockFragment())
			require.NoError(c.t, err)
			for _, hf := range fields {
				if hf.Name == ":status" {
					status = hf.Value
				}
			}
			if f.StreamEnded() {
				return status
			}
		case *http2.DataFrame:
			if f.StreamEnded() {
				return status
			}
		}
	}
}

// awaitGoAway reads until the server has sent GOAWAY, and returns its error
// code.
func (c *rawH2Client) awaitGoAway() http2.ErrCode {
	c.t.Helper()
	for c.goAway == nil {
		c.next()
	}
	return *c.goAway
}

// shutdown starts a graceful shutdown of srv and returns a channel that
// receives its result.
func shutdown(srv *httptest.Server) <-chan error {
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		done <- srv.Config.Shutdown(ctx)
	}()
	return done
}

// TestShutdownServesConnectionAwaitingRouting checks that a connection which
// srv accepted before Shutdown, but which only sends its first request
// afterwards, has that request served and is then closed gracefully.
func TestShutdownServesConnectionAwaitingRouting(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(okHandler))
	_, err := gmux.ConfigureServer(srv.Config, nil)
	require.NoError(t, err)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	// idle has been handed to the backend. Shutdown sends it GOAWAY, which
	// tells the test that the backend has shut down.
	idle := dialRawH2(t, srv)
	idle.get()
	require.Equal(t, "200", idle.awaitResponse())

	// pending has completed the SETTINGS exchange with gmux but has not sent
	// a request, so gmux has not yet decided where to route it.
	pending := dialRawH2(t, srv)
	for acked := false; !acked; {
		sf, ok := pending.next().(*http2.SettingsFrame)
		acked = ok && sf.IsAck()
	}

	shutdownDone := shutdown(srv)
	require.Equal(t, http2.ErrCodeNo, idle.awaitGoAway())

	pending.get()
	assert.Equal(t, "200", pending.awaitResponse())
	assert.Equal(t, http2.ErrCodeNo, pending.awaitGoAway())

	idle.conn.Close()
	pending.conn.Close()
	assert.NoError(t, <-shutdownDone)
}

func newClientCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "gmux-test-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// observedTLS makes an HTTP/2 request with a client certificate and returns
// the Request.TLS observed by the handler.
func observedTLS(t *testing.T, withGmux bool, clientCert tls.Certificate) *tls.ConnectionState {
	t.Helper()
	observed := make(chan *tls.ConnectionState, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed <- r.TLS
		_, _ = io.WriteString(w, "ok")
	}))
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	if withGmux {
		_, err := gmux.ConfigureServer(srv.Config, nil)
		require.NoError(t, err)
	}
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	cfg := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	cfg.Certificates = []tls.Certificate{clientCert}
	cfg.NextProtos = []string{http2.NextProtoTLS}
	transport := &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: cfg}
	t.Cleanup(transport.CloseIdleConnections)
	resp, err := (&http.Client{Transport: transport}).Get(srv.URL)
	require.NoError(t, err)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	require.Equal(t, 2, resp.ProtoMajor)
	return <-observed
}

func TestRequestTLSMatchesNetHTTP(t *testing.T) {
	cert := newClientCert(t)
	want := observedTLS(t, false, cert)
	got := observedTLS(t, true, cert)

	require.NotNil(t, want)
	require.NotNil(t, got, "Request.TLS must be set for HTTP/2 requests served through gmux")
	assert.Equal(t, want.Version, got.Version)
	assert.Equal(t, want.CipherSuite, got.CipherSuite)
	assert.Equal(t, want.NegotiatedProtocol, got.NegotiatedProtocol)
	assert.Equal(t, want.ServerName, got.ServerName)
	assert.Equal(t, want.HandshakeComplete, got.HandshakeComplete)
	require.Len(t, got.PeerCertificates, 1)
	assert.Equal(t, cert.Certificate[0], got.PeerCertificates[0].Raw)
}

func TestConnStateReportedOncePerConnection(t *testing.T) {
	var (
		mu     sync.Mutex
		counts = map[http.ConnState]int{}
		other  int
	)
	closed := make(chan struct{}, 8)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(okHandler))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		mu.Lock()
		counts[s]++
		if _, ok := c.(*tls.Conn); !ok {
			other++
		}
		mu.Unlock()
		if s == http.StateClosed {
			closed <- struct{}{}
		}
	}
	_, err := gmux.ConfigureServer(srv.Config, nil)
	require.NoError(t, err)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	cfg := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	cfg.NextProtos = []string{http2.NextProtoTLS}
	transport := &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: cfg}
	client := &http.Client{Transport: transport}
	for i := 0; i < 3; i++ { // several requests over one connection
		resp, err := client.Get(srv.URL)
		require.NoError(t, err)
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		require.Equal(t, 2, resp.ProtoMajor)
	}
	transport.CloseIdleConnections()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for StateClosed")
	}

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, counts[http.StateNew], "counts: %v", counts)
	assert.Equal(t, 1, counts[http.StateClosed], "counts: %v", counts)
	assert.Zero(t, other, "ConnState must only observe client connections")
}

func TestHTTP2TLSRequirementsEnforced(t *testing.T) {
	const prohibited = tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA
	prohibitedCipherSuite := func(c *tls.Config) {
		c.MaxVersion = tls.VersionTLS12
		c.CipherSuites = []uint16{prohibited}
	}
	tls11 := func(c *tls.Config) {
		c.MinVersion = tls.VersionTLS10
		c.MaxVersion = tls.VersionTLS11
	}
	for name, test := range map[string]struct {
		conf   *http2.Server
		client func(*tls.Config)
		served bool
	}{
		"prohibited cipher suite":           {nil, prohibitedCipherSuite, false},
		"TLS 1.1":                           {nil, tls11, false},
		"prohibited cipher suite permitted": {&http2.Server{PermitProhibitedCipherSuites: true}, prohibitedCipherSuite, true},
	} {
		t.Run(name, func(t *testing.T) {
			var served atomic.Bool
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				served.Store(true)
				okHandler(w, r)
			}))
			srv.TLS = &tls.Config{
				MinVersion:   tls.VersionTLS10,
				CipherSuites: []uint16{prohibited, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
			}
			_, err := gmux.ConfigureServer(srv.Config, test.conf)
			require.NoError(t, err)
			srv.EnableHTTP2 = true
			srv.StartTLS()
			t.Cleanup(srv.Close)

			cfg := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			test.client(cfg)
			transport := &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: cfg}
			t.Cleanup(transport.CloseIdleConnections)
			resp, err := (&http.Client{Transport: transport}).Get(srv.URL)
			if test.served {
				require.NoError(t, err)
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				assert.Equal(t, 2, resp.ProtoMajor)
			} else {
				assert.Error(t, err)
			}
			assert.Equal(t, test.served, served.Load())
		})
	}
}

func TestSettingsConsistentDuringRequest(t *testing.T) {
	conf := &http2.Server{
		MaxConcurrentStreams: 7,
		MaxReadFrameSize:     1 << 20,
	}
	testServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/plain")
		_, _ = io.WriteString(w, "ok")
	}))
	_, err := gmux.ConfigureServer(testServer.Config, conf)
	require.NoError(t, err)
	testServer.EnableHTTP2 = true
	testServer.StartTLS()
	t.Cleanup(testServer.Close)

	baseTransport := testServer.Client().Transport.(*http.Transport)
	baseTLS := baseTransport.TLSClientConfig.Clone()
	baseTLS.NextProtos = []string{http2.NextProtoTLS}

	recordedConnCh := make(chan *recordingConn, 1)
	clientTransport := &http2.Transport{
		TLSClientConfig: baseTLS,
		DialTLSContext: func(_ context.Context, network, addr string, cfg *tls.Config) (net.Conn, error) {
			dialTLS := cfg
			if dialTLS == nil {
				dialTLS = baseTLS.Clone()
			}
			conn, err := tls.Dial(network, addr, dialTLS)
			if err != nil {
				return nil, err
			}
			recording := &recordingConn{Conn: conn}
			recordedConnCh <- recording
			return recording, nil
		},
	}
	t.Cleanup(clientTransport.CloseIdleConnections)

	client := &http.Client{Transport: clientTransport}
	resp, err := client.Get(testServer.URL)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	clientTransport.CloseIdleConnections()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "ok", string(body))

	var recordedConn *recordingConn
	select {
	case recordedConn = <-recordedConnCh:
	default:
		t.Fatal("missing recorded client connection")
	}

	receivedSettings, err := collectNonACKSettings(recordedConn.Bytes())
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(receivedSettings), 2, "expected sniffing SETTINGS and backend SETTINGS")
	for _, settings := range receivedSettings[1:] {
		require.Equal(t, receivedSettings[0], settings)
	}
	require.Contains(t, receivedSettings[0], http2.Setting{ID: http2.SettingMaxConcurrentStreams, Val: conf.MaxConcurrentStreams})
	require.Contains(t, receivedSettings[0], http2.Setting{ID: http2.SettingMaxFrameSize, Val: conf.MaxReadFrameSize})
}

func BenchmarkConfigureServer(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := gmux.ConfigureServer(&http.Server{}, nil)
		require.NoError(b, err)
	}
}

type recordingConn struct {
	net.Conn
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *recordingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.mu.Lock()
		_, _ = c.buf.Write(p[:n])
		c.mu.Unlock()
	}
	return n, err
}

func (c *recordingConn) Bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf.Bytes()...)
}

func collectNonACKSettings(payload []byte) ([][]http2.Setting, error) {
	framer := http2.NewFramer(nil, bytes.NewReader(payload))
	var settingsFrames [][]http2.Setting
	for {
		frame, err := framer.ReadFrame()
		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			return settingsFrames, nil
		default:
			return nil, err
		}

		switch frame := frame.(type) {
		case *http2.SettingsFrame:
			if frame.IsAck() {
				continue
			}
			settingValues, err := settingsFromFrame(frame)
			if err != nil {
				return nil, err
			}
			settingsFrames = append(settingsFrames, settingValues)
		case *http2.GoAwayFrame:
			return nil, fmt.Errorf("unexpected GoAwayFrame")
		default:
			continue
		}
	}
}

func settingsFromFrame(frame *http2.SettingsFrame) ([]http2.Setting, error) {
	var settings []http2.Setting
	if err := frame.ForeachSetting(func(s http2.Setting) error {
		settings = append(settings, s)
		return nil
	}); err != nil {
		return nil, err
	}
	return settings, nil
}

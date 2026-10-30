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

package gmux

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"golang.org/x/net/http2"
)

// serverBridge connects frontendServer, which accepts client connections, to
// backendServer, which serves HTTP/2 on the ones gmux does not route to gRPC.
//
// Requests served this way still go to frontendServer's handler, with the
// client's TLS state and the connection context that frontendServer created.
type serverBridge struct {
	// frontendServer is the server passed to ConfigureServer.
	frontendServer *http.Server
	// backendServer is gmux's own server. It never listens.
	backendServer *http.Server
	// idleTimeout, if non-zero, overrides frontendServer.IdleTimeout.
	idleTimeout time.Duration
}

// newServerBridge configures srv for HTTP/2 and returns its bridge.
//
// idleTimeout, if non-zero, overrides srv.IdleTimeout for backendServer only.
// It exists for ConfigureServer, whose http2.Server has an IdleTimeout that
// http.HTTP2Config has no equivalent for.
func newServerBridge(srv *http.Server, idleTimeout time.Duration) (*serverBridge, error) {
	// An "h2" entry means HTTP/2 is already set up on the server, and gmux would
	// then be bypassed for every HTTP/2 connection over TLS. This error guards
	// against that.
	if _, ok := srv.TLSNextProto[http2.NextProtoTLS]; ok {
		return nil, errors.New("gmux: HTTP/2 is already configured on srv, for example by http2.ConfigureServer")
	}
	if srv.TLSConfig == nil {
		srv.TLSConfig = new(tls.Config)
	}
	if err := checkCipherSuites(srv.TLSConfig); err != nil {
		return nil, err
	}
	for _, proto := range []string{http2.NextProtoTLS, "http/1.1"} {
		if !slices.Contains(srv.TLSConfig.NextProtos, proto) {
			srv.TLSConfig.NextProtos = append(srv.TLSConfig.NextProtos, proto)
		}
	}
	b := &serverBridge{frontendServer: srv, idleTimeout: idleTimeout}
	b.backendServer = b.newBackendServer()
	return b, nil
}

// newBackendServer returns an http.Server that serves HTTP/2 connections with
// the handler and settings of frontendServer.
func (b *serverBridge) newBackendServer() *http.Server {
	frontend := b.frontendServer
	server := &http.Server{
		// Resolve the handler at request time, as net/http itself does, so
		// that later changes to frontendServer.Handler take effect.
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler := frontend.Handler
			if handler == nil {
				handler = http.DefaultServeMux
			}
			handler.ServeHTTP(w, r)
		}),
		DisableGeneralOptionsHandler: frontend.DisableGeneralOptionsHandler,
		ReadTimeout:                  frontend.ReadTimeout,
		ReadHeaderTimeout:            frontend.ReadHeaderTimeout,
		WriteTimeout:                 frontend.WriteTimeout,
		IdleTimeout:                  frontend.IdleTimeout,
		MaxHeaderBytes:               frontend.MaxHeaderBytes,
		MaxHeaderValueCount:          frontend.MaxHeaderValueCount,
		DisableClientPriority:        frontend.DisableClientPriority,
		ErrorLog:                     frontend.ErrorLog,
		HTTP2:                        frontend.HTTP2,
		// ConnState is not copied: frontendServer already reports each connection.
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if bc, ok := c.(*backendConn); ok && bc.ctx != nil {
				return bc.ctx
			}
			return ctx
		},
		// TLSConfig is left nil: net/http enables HTTP/2 on Serve when no
		// TLSConfig is set, and backendServer never performs a handshake.
	}
	if b.idleTimeout != 0 {
		server.IdleTimeout = b.idleTimeout
	}
	return server
}

// checkCipherSuites mirrors the validation historically performed by
// golang.org/x/net/http2.ConfigureServer.
func checkCipherSuites(cfg *tls.Config) error {
	if cfg.CipherSuites == nil || cfg.MinVersion >= tls.VersionTLS13 {
		return nil
	}
	for _, cs := range cfg.CipherSuites {
		switch cs {
		case tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256:
			return nil
		}
	}
	return errors.New("gmux: TLSConfig.CipherSuites is missing an HTTP/2-required AES_128_GCM_SHA256 cipher " +
		"(need at least one of TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256 or TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256)")
}

// backendConn is a connection handed to backendServer. It carries the TLS
// state of the client connection, which makes net/http serve it as HTTP/2 over
// TLS, and the per-connection context created by frontendServer.
type backendConn struct {
	net.Conn
	ctx       context.Context
	state     tls.ConnectionState
	closeOnce sync.Once
	closed    chan struct{}
}

func (c *backendConn) ConnectionState() tls.ConnectionState {
	return c.state
}

func (c *backendConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// serveConn serves HTTP/2 on conn, blocking until the connection is closed.
//
// ctx is the per-connection base context supplied by net/http, and may be nil.
func (b *serverBridge) serveConn(ctx context.Context, conn net.Conn) {
	var state tls.ConnectionState
	if cs, ok := conn.(connectionStater); ok {
		state = cs.ConnectionState()
	}
	b.serve(&backendConn{Conn: conn, ctx: ctx, state: state, closed: make(chan struct{})})
}

// probeTLSState is the TLS state presented to backendServer for the initial
// SETTINGS probe, which has no client connection. net/http requires TLS 1.2
// or later and a permitted cipher suite before it serves HTTP/2.
var probeTLSState = tls.ConnectionState{
	Version:            tls.VersionTLS13,
	HandshakeComplete:  true,
	CipherSuite:        tls.TLS_AES_128_GCM_SHA256,
	NegotiatedProtocol: http2.NextProtoTLS,
}

// probeServe serves HTTP/2 on conn in the same way as serveConn, blocking
// until the connection is closed. It is used to introspect the initial
// SETTINGS frame emitted by backendServer.
func (b *serverBridge) probeServe(conn net.Conn) {
	b.serve(&backendConn{Conn: conn, state: probeTLSState, closed: make(chan struct{})})
}

// serve serves HTTP/2 on conn and blocks until it is closed.
func (b *serverBridge) serve(conn *backendConn) {
	lis := &singleConnListener{conn: conn}
	b.backendServer.Serve(lis)
	if !lis.accepted {
		// backendServer has shut down, but the connection arrived before that.
		// Serve it on a server of its own, which closes it once its requests
		// are done.
		server := b.newBackendServer()
		server.SetKeepAlivesEnabled(false)
		server.Serve(lis)
	}
	if !lis.accepted {
		conn.Close()
	}
	<-conn.closed
}

// shutdown sends GOAWAY to the connections served by backendServer and waits
// for them to drain. frontendServer's Shutdown waits for its own connections,
// which includes the client connections these are proxied from.
func (b *serverBridge) shutdown() {
	b.backendServer.Shutdown(context.Background())
}

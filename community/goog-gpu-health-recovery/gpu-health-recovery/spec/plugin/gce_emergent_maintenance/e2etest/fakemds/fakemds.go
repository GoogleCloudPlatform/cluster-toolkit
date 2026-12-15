// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package fakemds is a scriptable fake of the GCE Metadata Server's
// upcoming-maintenance endpoint.
//
// A Server listens on a loopback address that tests pass to the plugin as
// metadata_host in its plugin config. It answers the Nth request for Path
// with the Nth scripted Step and records every request it receives.
package fakemds

import (
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Path and Query are the URL path and query string of the upcoming-maintenance
// endpoint.
const (
	Path  = "/computeMetadata/v1/instance/upcoming-maintenance"
	Query = "alt=json"
)

// Fault is a connection failure a Step injects in place of a full response.
type Fault int

const (
	// NoFault sends the response normally.
	NoFault Fault = iota
	// Reset closes the connection with a TCP RST before sending any response.
	Reset
	// TruncateBody sends the status line, headers that announce the whole
	// Body, and the first half of Body, then closes the connection.
	TruncateBody
)

// Step is how the server answers one request.
type Step struct {
	// Status is the HTTP status code. Zero means 200.
	Status int
	// Body is the response body, sent byte for byte.
	Body string
	// Header holds extra response headers, such as Location.
	Header map[string]string
	// Hang holds the request open without responding until the client
	// disconnects or the server is closed.
	Hang bool
	// Drip, if positive, sends the headers at once and then one byte of Body
	// per Drip interval.
	Drip time.Duration
	// Pad streams this many space characters after Body, for bodies over the
	// plugin's size limit.
	Pad int64
	// Fault injects a connection failure.
	Fault Fault
}

// Request is one request the server received.
type Request struct {
	Method string
	// Path and RawQuery are the request URL's path and query string.
	Path     string
	RawQuery string
	// Host is the Host header.
	Host string
	// RequestURI is the request target as sent on the request line. It is an
	// absolute URL when the client treated the server as an HTTP proxy.
	RequestURI string
	Header     http.Header
	// Time is when the request arrived.
	Time time.Time
	// Responded reports whether the server finished handling the request.
	Responded bool
	// Sent is the number of response body bytes the server wrote before the
	// response ended or the client went away. It is final once Responded is
	// true.
	Sent int64
}

// Server is a fake metadata server. Create one with Start or Listen.
type Server struct {
	ln   net.Listener
	srv  *http.Server
	stop chan struct{}

	mu       sync.Mutex
	steps    []Step
	routes   map[string]Step
	served   int // Requests for Path answered from steps so far.
	requests []*Request
	closed   bool
}

// Start starts a server on an IPv4 loopback port. See Listen.
func Start(steps ...Step) (*Server, error) {
	return Listen("tcp4", "127.0.0.1:0", steps...)
}

// Listen starts a server on the given network address. The Nth request for
// Path gets steps[N-1]; requests after the last step get the last step again.
// Requests for a path with no Handle route get a 404.
func Listen(network, addr string, steps ...Step) (*Server, error) {
	ln, err := net.Listen(network, addr)
	if err != nil {
		return nil, err
	}
	s := &Server{
		ln:     ln,
		stop:   make(chan struct{}),
		steps:  steps,
		routes: make(map[string]Step),
	}
	s.srv = &http.Server{
		Handler: http.HandlerFunc(s.serve),
		// Injected faults make net/http log; keep test output quiet.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	go func() { _ = s.srv.Serve(ln) }()
	return s, nil
}

// Addr returns the server's host:port, the value for metadata_host.
func (s *Server) Addr() string {
	return s.ln.Addr().String()
}

// Handle makes the server answer every request for path with step. It is for
// paths other than Path, such as a redirect target.
func (s *Server) Handle(path string, step Step) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routes[path] = step
}

// Requests returns the requests received so far, in arrival order.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Request, len(s.requests))
	for i, r := range s.requests {
		out[i] = *r
	}
	return out
}

// WaitForRequests waits until at least n requests have arrived. It reports
// false if that takes longer than timeout.
func (s *Server) WaitForRequests(n int, timeout time.Duration) bool {
	return s.waitFor(timeout, func(reqs []Request) bool { return len(reqs) >= n })
}

// WaitForResponses waits until the server has finished handling at least n
// requests. It reports false if that takes longer than timeout.
func (s *Server) WaitForResponses(n int, timeout time.Duration) bool {
	return s.waitFor(timeout, func(reqs []Request) bool {
		done := 0
		for _, r := range reqs {
			if r.Responded {
				done++
			}
		}
		return done >= n
	})
}

func (s *Server) waitFor(timeout time.Duration, cond func([]Request) bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond(s.Requests()) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

// Close stops the server and releases every request it is holding open.
func (s *Server) Close() {
	s.mu.Lock()
	wasClosed := s.closed
	s.closed = true
	s.mu.Unlock()
	if wasClosed {
		return
	}
	close(s.stop)
	_ = s.srv.Close()
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	rec := &Request{
		Method:     r.Method,
		Path:       r.URL.Path,
		RawQuery:   r.URL.RawQuery,
		Host:       r.Host,
		RequestURI: r.RequestURI,
		Header:     r.Header.Clone(),
		Time:       time.Now(),
	}
	s.mu.Lock()
	s.requests = append(s.requests, rec)
	step := s.nextStepLocked(r.URL.Path)
	s.mu.Unlock()

	sent := s.respond(w, r, step)

	s.mu.Lock()
	rec.Sent = sent
	rec.Responded = true
	s.mu.Unlock()
}

func (s *Server) nextStepLocked(path string) Step {
	if step, ok := s.routes[path]; ok {
		return step
	}
	if path != Path {
		return Step{
			Status: http.StatusNotFound,
			Body:   "fakemds: route not found",
			Header: map[string]string{
				"Content-Type":           "text/plain; charset=utf-8",
				"X-Content-Type-Options": "nosniff",
			},
		}
	}
	if len(s.steps) == 0 {
		return Step{Status: http.StatusInternalServerError, Body: "fakemds: no steps scripted"}
	}
	i := min(s.served, len(s.steps)-1)
	s.served++
	return s.steps[i]
}

// respond answers one request as step says and returns the number of body
// bytes written.
func (s *Server) respond(w http.ResponseWriter, r *http.Request, step Step) int64 {
	status := step.Status
	if status == 0 {
		status = http.StatusOK
	}
	if step.Hang {
		select {
		case <-r.Context().Done():
		case <-s.stop:
		}
		return 0
	}
	if step.Fault != NoFault {
		return injectFault(w, status, step)
	}

	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Metadata-Flavor", "Google")
	for k, v := range step.Header {
		h.Set(k, v)
	}
	if step.Pad == 0 {
		h.Set("Content-Length", strconv.Itoa(len(step.Body)))
	}
	w.WriteHeader(status)

	if step.Drip > 0 {
		return s.writeDripBody(w, r, step.Body, step.Drip)
	}
	return writePaddedBody(w, step.Body, step.Pad)
}

func (s *Server) writeDripBody(w http.ResponseWriter, r *http.Request, body string, interval time.Duration) int64 {
	var sent int64
	flush(w)
	for i := 0; i < len(body); i++ {
		select {
		case <-r.Context().Done():
			return sent
		case <-s.stop:
			return sent
		case <-time.After(interval):
		}
		n, err := io.WriteString(w, body[i:i+1])
		sent += int64(n)
		if err != nil {
			return sent
		}
		flush(w)
	}
	return sent
}

func writePaddedBody(w http.ResponseWriter, body string, pad int64) int64 {
	var sent int64
	n, err := io.WriteString(w, body)
	sent += int64(n)
	if err != nil {
		return sent
	}
	chunk := strings.Repeat(" ", 64<<10)
	for remaining := pad; remaining > 0; {
		c := chunk
		if remaining < int64(len(c)) {
			c = c[:remaining]
		}
		n, err := io.WriteString(w, c)
		sent += int64(n)
		remaining -= int64(n)
		if err != nil {
			return sent
		}
	}
	return sent
}

func flush(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// injectFault takes over the connection to fail it the way step.Fault says
// and returns the number of body bytes written.
func injectFault(w http.ResponseWriter, status int, step Step) int64 {
	hj, ok := w.(http.Hijacker)
	if !ok {
		// net/http's HTTP/1 ResponseWriter always supports hijacking.
		panic("fakemds: ResponseWriter does not support hijacking")
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return 0
	}
	defer func() { _ = conn.Close() }()
	switch step.Fault {
	case Reset:
		// Closing with SO_LINGER set to 0 sends an RST instead of a FIN.
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		return 0
	case TruncateBody:
		half := step.Body[:len(step.Body)/2]
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", status, http.StatusText(status), len(step.Body))
		n, _ := io.WriteString(conn, half)
		return int64(n)
	}
	return 0
}

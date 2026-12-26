package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestHTTPServerDefaults(t *testing.T) {
	s := newHTTPServer("", nil)
	if s.ReadHeaderTimeout != 5*time.Second || s.ReadTimeout != 30*time.Second || s.WriteTimeout != 30*time.Second || s.IdleTimeout != 120*time.Second {
		t.Fatalf("unexpected server defaults: %+v", s)
	}
}

func TestServerBoundsSlowHeadersAndBody(t *testing.T) {
	for _, headers := range []bool{true, false} {
		t.Run(fmt.Sprint(headers), func(t *testing.T) {
			done := make(chan error, 1)
			s := newHTTPServer("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := io.ReadAll(r.Body)
				done <- err
			}))
			s.ReadHeaderTimeout = 40 * time.Millisecond
			s.ReadTimeout = 80 * time.Millisecond
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go s.Serve(l)
			defer s.Close()
			c, err := net.Dial("tcp", l.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(2 * time.Second))
			if headers {
				fmt.Fprint(c, "POST / HTTP/1.1\r\nHost: localhost\r\n")
				b := make([]byte, 1024)
				_, err = c.Read(b)
				if nerr, ok := err.(net.Error); ok && nerr.Timeout() {
					t.Fatal("headers were not bounded")
				}
			} else {
				fmt.Fprint(c, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 20\r\n\r\nx")
				select {
				case err := <-done:
					if err == nil {
						t.Fatal("expected body timeout")
					}
				case <-time.After(time.Second):
					t.Fatal("body was not bounded")
				}
			}
		})
	}
}

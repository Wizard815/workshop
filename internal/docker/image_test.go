package docker

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestDocker_ImagePortsSkipTheDaemons(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(rw, `{"Config":{"ExposedPorts":{"2375/tcp":{},"2376/tcp":{},"8070/tcp":{},"80/tcp":{},"9000/udp":{}}}}`)
	}))
	defer srv.Close()
	img, err := NewWithHTTP(srv.URL, srv.Client()).ImageConfig(context.Background(), "x:1")
	if err != nil || !slices.Equal(img.Ports, []int{8070}) {
		t.Fatalf("ports %v, %v", img.Ports, err)
	}
}

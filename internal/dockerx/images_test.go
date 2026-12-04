package dockerx

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestTarDockerfile(t *testing.T) {
	const dockerfile = "FROM node:22-bookworm-slim\nRUN true\n"

	r, err := tarDockerfile(dockerfile)
	if err != nil {
		t.Fatalf("tarDockerfile: %v", err)
	}

	tr := tar.NewReader(r)
	header, err := tr.Next()
	if err != nil {
		t.Fatalf("read first entry: %v", err)
	}
	if header.Name != "Dockerfile" {
		t.Errorf("entry name = %q, want Dockerfile", header.Name)
	}
	body, err := io.ReadAll(tr)
	if err != nil {
		t.Fatalf("read entry: %v", err)
	}
	if string(body) != dockerfile {
		t.Errorf("entry body = %q, want the Dockerfile", body)
	}
	if header.Size != int64(len(dockerfile)) {
		t.Errorf("entry size = %d, want %d", header.Size, len(dockerfile))
	}

	if _, err := tr.Next(); err != io.EOF {
		t.Error("build context holds more than the Dockerfile")
	}
}

func TestDecodeProgressWritesTheStream(t *testing.T) {
	in := strings.NewReader(`{"stream":"Step 1/2 : FROM busybox\n"}
{"stream":"Successfully built abc123\n"}
`)
	var out bytes.Buffer
	if err := decodeProgress(in, &out); err != nil {
		t.Fatalf("decodeProgress: %v", err)
	}
	if got := out.String(); !strings.Contains(got, "Step 1/2") || !strings.Contains(got, "Successfully built") {
		t.Errorf("output = %q, want both stream lines", got)
	}
}

// A build that fails reports it inside the stream, with HTTP 200 on the
// request that started it, so this is the only place the failure surfaces.
func TestDecodeProgressReportsAnErrorInTheStream(t *testing.T) {
	in := strings.NewReader(`{"stream":"Step 1/2 : FROM busybox\n"}
{"errorDetail":{"code":1,"message":"The command '/bin/sh -c false' returned a non-zero code: 1"},"error":"The command '/bin/sh -c false' returned a non-zero code: 1"}
`)
	var out bytes.Buffer
	err := decodeProgress(in, &out)
	if err == nil {
		t.Fatal("decodeProgress accepted a failed build")
	}
	if !strings.Contains(err.Error(), "non-zero code") {
		t.Errorf("error = %v, want the daemon message", err)
	}
}

func TestImageExposedPortsKeepsOnlyTCPInOrder(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"Id": "sha256:aaa",
			"Config": map[string]any{
				"ExposedPorts": map[string]any{"3000/tcp": struct{}{}, "80/tcp": struct{}{}, "53/udp": struct{}{}},
			},
		})
	})

	ports, err := c.ImageExposedPorts(context.Background(), "hexagon/img-x")
	if err != nil {
		t.Fatalf("ImageExposedPorts: %v", err)
	}
	if want := []int{80, 3000}; !slices.Equal(ports, want) {
		t.Errorf("ports = %v, want %v: ascending, and no UDP port a session could not publish", ports, want)
	}
}

func TestImageExposedPortsOfAnImageWithoutEXPOSEIsEmptyNotNil(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:aaa", "Config": map[string]any{}})
	})

	ports, err := c.ImageExposedPorts(context.Background(), "hexagon/img-x")
	if err != nil {
		t.Fatalf("ImageExposedPorts: %v", err)
	}
	if ports == nil || len(ports) != 0 {
		t.Errorf("ports = %#v, want an empty slice, which encodes as [] rather than null", ports)
	}
}

func TestImageExposedPortsOfAMissingImageIsErrImageNotFound(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"message": "No such image: hexagon/img-x"})
	})

	_, err := c.ImageExposedPorts(context.Background(), "hexagon/img-x")
	if !errors.Is(err, ErrImageNotFound) {
		t.Errorf("err = %v, want ErrImageNotFound", err)
	}
}

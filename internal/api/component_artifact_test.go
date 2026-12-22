package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

const (
	testArtifactsPath = "/api/orgs/acme/products/thermostat/component_artifacts"
	testImagesPath    = testArtifactsPath + "/images"
	testImageIndex    = `{"schemaVersion":2,"manifests":[{"digest":"sha256:<&>"}]}`
	// The SHA-256 of testImageIndex.
	testIndexDigest = "sha256:cb9a2cc79d580b80e4a963de77e094c9b74aa5aabc21661d8308a35f08678365"
	artifactJSON    = `{"uuid":"ca-1","namespace":"container","vendor":"ghcr.io","model":"acme/web","key":"image_digest",
		"version":"` + testIndexDigest + `","alternate_versions":["sha256:aa"],"label":"1.4.0","notes":null,
		"format":"image_reference","reference":"ghcr.io/acme/web@` + testIndexDigest + `","filename":null,"size":null,
		"sha256":null,"inserted_at":"2026-12-10T10:00:00.000000Z"}`
)

func testImage(t *testing.T, s string) ImageReference {
	t.Helper()
	ref, err := ParseImageReference(s)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func TestListComponentArtifacts(t *testing.T) {
	c, reqs := fakeDeploymentServer(t, func(int, deploymentRequest) (int, string) {
		return http.StatusOK, `{"data":[` + artifactJSON + `,{"uuid":"ca-2","format":"zigbee_ota","size":249856,"filename":"a.ota"}]}`
	})
	got, err := c.ListComponentArtifacts(context.Background(), "acme", "thermostat")
	if err != nil {
		t.Fatalf("ListComponentArtifacts: %v", err)
	}
	if r := (*reqs)[0]; r.Method != http.MethodGet || r.Path != testArtifactsPath {
		t.Errorf("request: %s %s", r.Method, r.Path)
	}
	if len(got) != 2 || got[0].Vendor != "ghcr.io" || got[0].Model != "acme/web" || got[0].Version != testIndexDigest ||
		len(got[0].AlternateVersions) != 1 || got[0].Size != nil || got[0].InsertedAt.IsZero() {
		t.Errorf("artifacts: %+v", got)
	}
	if got[1].Size == nil || *got[1].Size != 249856 || got[1].Filename != "a.ota" {
		t.Errorf("file artifact: %+v", got[1])
	}
}

// The index must arrive as the exact bytes given, since the server works the
// digest out from them.
func TestAddComponentImage(t *testing.T) {
	c, reqs := fakeDeploymentServer(t, func(int, deploymentRequest) (int, string) {
		return http.StatusCreated, `{"data":` + artifactJSON + `}`
	})
	noLabel := ""
	cases := map[string]struct {
		in   ImageInput
		want map[string]any
	}{
		"tag and digest": {
			ImageInput{Image: testImage(t, "ghcr.io/acme/web:1.4.0@"+testIndexDigest), Notes: "why"},
			map[string]any{"vendor": "ghcr.io", "model": "acme/web", "notes": "why", "reference": "ghcr.io/acme/web:1.4.0@" + testIndexDigest},
		},
		// Without a reference the server gives no label, rather than "latest".
		"neither": {
			ImageInput{Image: testImage(t, "acme/web")},
			map[string]any{"vendor": "docker.io", "model": "acme/web"},
		},
		"label removed": {
			ImageInput{Image: testImage(t, "postgres:16"), Label: &noLabel},
			map[string]any{"vendor": "docker.io", "model": "library/postgres", "reference": "docker.io/library/postgres:16", "label": ""},
		},
	}
	for name, tc := range cases {
		*reqs = nil
		tc.in.Index = []byte(testImageIndex)
		tc.want["index"] = testImageIndex
		a, err := c.AddComponentImage(context.Background(), "acme", "thermostat", tc.in)
		if err != nil || a.UUID != "ca-1" {
			t.Fatalf("%s: %+v, %v", name, a, err)
		}
		r := (*reqs)[0]
		if r.Method != http.MethodPost || r.Path != testImagesPath || len(r.Body) != len(tc.want) {
			t.Errorf("%s: %s %s %+v", name, r.Method, r.Path, r.Body)
		}
		for k, v := range tc.want {
			if r.Body[k] != v {
				t.Errorf("%s: body[%q] = %v, want %v", name, k, r.Body[k], v)
			}
		}
	}
}

func TestAddComponentImageRefusesBadIndex(t *testing.T) {
	c, reqs := fakeDeploymentServer(t, func(int, deploymentRequest) (int, string) { return http.StatusCreated, `{}` })
	cases := map[string]struct {
		index []byte
		want  string
	}{
		"empty":         {nil, "index is empty"},
		"too big":       {make([]byte, MaxImageIndexBytes+1), "reads at most"},
		"not UTF-8":     {[]byte("{\xff}"), "not UTF-8"},
		"added newline": {[]byte(testImageIndex + "\n"), "not " + testIndexDigest},
	}
	for name, tc := range cases {
		_, err := c.AddComponentImage(context.Background(), "acme", "thermostat",
			ImageInput{Image: testImage(t, "acme/web@"+testIndexDigest), Index: tc.index})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", name, tc.want, err)
		}
	}
	if len(*reqs) != 0 {
		t.Errorf("nothing should be sent, got %+v", *reqs)
	}
}

// Every 404 looks the same, so what else the server answers says why.
func TestComponentArtifactsNotFound(t *testing.T) {
	const listBody, product = `{"data":[]}`, `{"data":{"name":"thermostat"}}`
	cases := map[string]struct {
		routes            map[string]string
		wantList, wantAdd error
		wantText          string
	}{
		"before v2.6.0": {map[string]string{testProductPath: product}, ErrComponentArtifactsUnsupported, ErrComponentArtifactsUnsupported, ""},
		"v2.6.1":        {map[string]string{testProductPath: product, testArtifactsPath: listBody}, nil, ErrAddImageUnsupported, ""},
		"no product":    {nil, nil, nil, "product acme/thermostat not found"},
	}
	for name, tc := range cases {
		c, _ := fakeErrorServer(t, tc.routes)
		_, listErr := c.ListComponentArtifacts(context.Background(), "acme", "thermostat")
		_, addErr := c.AddComponentImage(context.Background(), "acme", "thermostat",
			ImageInput{Image: testImage(t, "acme/web:1"), Index: []byte(testImageIndex)})
		if tc.wantText != "" {
			for _, err := range []error{listErr, addErr} {
				if !isNotFound(err) || !strings.Contains(err.Error(), tc.wantText) {
					t.Errorf("%s: %v", name, err)
				}
			}
			continue
		}
		if !errors.Is(listErr, tc.wantList) || !errors.Is(addErr, tc.wantAdd) {
			t.Errorf("%s: list %v, add %v", name, listErr, addErr)
		}
	}
}

func TestAddComponentImagePassesOnRefusal(t *testing.T) {
	c, reqs := fakeDeploymentServer(t, func(int, deploymentRequest) (int, string) {
		return http.StatusUnprocessableEntity, `{"errors":{"detail":"No device in this product reports a component of that model."}}`
	})
	_, err := c.AddComponentImage(context.Background(), "acme", "thermostat",
		ImageInput{Image: testImage(t, "acme/web:1"), Index: []byte(testImageIndex)})
	if err == nil || !strings.Contains(err.Error(), "No device in this product") || len(*reqs) != 1 {
		t.Errorf("err = %v after %d requests", err, len(*reqs))
	}
}

// The results match NervesHub.ComponentArtifacts.ImageRegistry.parse/2.
func TestParseImageReference(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for in, want := range map[string]ImageReference{
		"ghcr.io/acme/web:1.4.0":            {"ghcr.io", "acme/web", "1.4.0", ""},
		"acme/web@" + digest:                {"docker.io", "acme/web", "", digest},
		"acme/web:1@" + digest:              {"docker.io", "acme/web", "1", digest},
		"postgres":                          {"docker.io", "library/postgres", "", ""},
		"docker.io/postgres:16":             {"docker.io", "library/postgres", "16", ""},
		"index.docker.io/acme/web:1":        {"docker.io", "acme/web", "1", ""},
		"localhost/web:1":                   {"localhost", "web", "1", ""},
		"registry.example.com:5000/a/b/c":   {"registry.example.com:5000", "a/b/c", "", ""},
		"registry.example.com:5000/a/b:tag": {"registry.example.com:5000", "a/b", "tag", ""},
	} {
		if got, err := ParseImageReference(in); err != nil || got != want {
			t.Errorf("%s: %+v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", " ", ":1.4.0", "@" + digest, "acme/web:", "acme/web@", "acme/web@sha256:abc", "Acme/Web:1",
		"https://ghcr.io/acme/web:1", "ghcr.io/", "acme/web:a:b", "acme/web:-x", "acme//web"} {
		if got, err := ParseImageReference(in); err == nil {
			t.Errorf("%q should be refused, got %+v", in, got)
		}
	}
}

func TestUploadComponentArtifact(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
		}
		got = r
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"data":`+artifactJSON+`}`)
	}))
	t.Cleanup(srv.Close)
	label := ""
	a, err := newTestClient(t, srv).UploadComponentArtifact(context.Background(), "acme", "thermostat", "dir/power.uf2",
		strings.NewReader("contents"), ComponentArtifactInput{Namespace: "mcu", Vendor: "raspberrypi", Model: "rp2350", Version: "1.5.0", Label: &label})
	if err != nil || a.UUID != "ca-1" {
		t.Fatalf("UploadComponentArtifact: %+v, %v", a, err)
	}
	if got.Method != http.MethodPost || got.URL.Path != testArtifactsPath {
		t.Errorf("request: %s %s", got.Method, got.URL.Path)
	}
	// A label given as "" is sent; what wasn't given is left to the server.
	want := map[string][]string{"namespace": {"mcu"}, "vendor": {"raspberrypi"}, "model": {"rp2350"}, "version": {"1.5.0"}, "label": {""}}
	if !reflect.DeepEqual(map[string][]string(got.MultipartForm.Value), want) {
		t.Errorf("fields: %v", got.MultipartForm.Value)
	}
	files := got.MultipartForm.File["file"]
	if len(files) != 1 || files[0].Filename != "power.uf2" {
		t.Fatalf("files: %+v", files)
	}
	f, err := files[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if b, _ := io.ReadAll(f); string(b) != "contents" {
		t.Errorf("contents: %q", b)
	}
}

// An upload a server can't take isn't always a 404: one over 1 MB is refused,
// or cut off, before a server without the endpoint looks for its route.
func TestUploadComponentArtifactErrors(t *testing.T) {
	const missing, listed = http.StatusNotFound, http.StatusOK
	cases := map[string]struct {
		upload, probe, list int // 0 cuts the connection
		want                string
	}{
		"small, no endpoint":   {missing, missing, listed, ErrUploadComponentArtifactUnsupported.Error()},
		"large, no endpoint":   {413, missing, listed, ErrUploadComponentArtifactUnsupported.Error()},
		"cut off, no endpoint": {0, missing, listed, ErrUploadComponentArtifactUnsupported.Error()},
		"before v2.6.0":        {413, missing, missing, ErrComponentArtifactsUnsupported.Error()},
		"over the limit":       {413, 422, listed, "larger than this NervesHub server accepts"},
		"cut off":              {0, 422, listed, "api: POST"},
		"refused":              {422, 500, listed, "api: 422"},
	}
	for name, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			status := tc.list
			switch {
			case strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/"):
				status = tc.upload
			case r.Method == http.MethodPost:
				status = tc.probe
			case r.URL.Path == testProductPath:
				status = http.StatusOK
			}
			if status == 0 {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(status)
			fmt.Fprint(w, `{"data":[]}`)
		}))
		if name == "before v2.6.0" {
			srv.Config.Handler = productOnly(srv.Config.Handler)
		}
		_, err := newTestClient(t, srv).UploadComponentArtifact(context.Background(), "acme", "thermostat", "a.bin",
			strings.NewReader("x"), ComponentArtifactInput{Namespace: "a", Vendor: "b", Model: "c"})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", name, tc.want, err)
		}
		srv.Close()
	}
}

// productOnly answers a product's own path with a product, which isn't a list.
func productOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == testProductPath {
			fmt.Fprint(w, `{"data":{"name":"thermostat"}}`)
			return
		}
		next.ServeHTTP(w, r)
	})
}

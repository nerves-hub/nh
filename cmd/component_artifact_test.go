package cmd

import (
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	artifactsCmdPath  = "/api/orgs/acme/products/thermostat/component_artifacts"
	artifactIndex     = `{"schemaVersion":2,"manifests":[{"digest":"sha256:<&>"}]}`
	artifactDigest    = "sha256:cb9a2cc79d580b80e4a963de77e094c9b74aa5aabc21661d8308a35f08678365"
	artifactImageJSON = `{"uuid":"ca-1","namespace":"container","vendor":"ghcr.io","model":"acme/web","key":"image_digest",
		"version":"` + artifactDigest + `","label":"1.4.0","format":"image_reference",
		"reference":"ghcr.io/acme/web@` + artifactDigest + `","size":null,"inserted_at":"2026-12-10T10:00:00Z"}`
)

func TestComponentArtifactList(t *testing.T) {
	srv, _ := releaseFake(t, map[string]route{
		"GET " + artifactsCmdPath: {200, `{"data":[` + artifactImageJSON + `,{"uuid":"ca-2","namespace":"zigbee","vendor":"1286",
			"model":"SNZB-02D","key":"firmware","version":"0x00001006","label":null,"format":"zigbee_ota","size":249856}]}`},
	})
	out, err := execCmd(t, "", releaseArgs(srv, "component-artifact", "list")...)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	assertContains(t, out, "NAMESPACE", "acme/web", artifactDigest[:19]+"  1.4.0", "2026-12-10 10:00:00 UTC", "ca-1",
		"SNZB-02D", "0x00001006", "244.0 KiB", "ca-2")
	if strings.Contains(out, artifactDigest) {
		t.Errorf("the table should shorten the digest:\n%s", out)
	}

	out, err = execCmd(t, "", releaseArgs(srv, "component-artifacts", "list", "-o", "json")...)
	var got []map[string]any
	if err != nil || json.Unmarshal([]byte(out), &got) != nil || len(got) != 2 || got[0]["version"] != artifactDigest {
		t.Errorf("json: %q (%v)", out, err)
	}
}

func TestComponentArtifactListEmpty(t *testing.T) {
	srv, _ := releaseFake(t, map[string]route{"GET " + artifactsCmdPath: {200, `{"data":[]}`}})
	out, err := execCmd(t, "", releaseArgs(srv, "component-artifact", "list")...)
	if err != nil || !strings.Contains(out, "No component artifacts found in acme/thermostat.") {
		t.Errorf("empty list: %q (%v)", out, err)
	}
}

func TestComponentArtifactAddImage(t *testing.T) {
	srv, reqs := releaseFake(t, map[string]route{
		"POST " + artifactsCmdPath + "/images": {201, `{"data":` + artifactImageJSON + `}`},
	})
	file := filepath.Join(t.TempDir(), "index.json")
	if err := os.WriteFile(file, []byte(artifactIndex), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := execCmd(t, "", releaseArgs(srv, "component-artifact", "add-image", "ghcr.io/acme/web:1.4.0",
		"--index", file, "--digest", artifactDigest, "--label", "Relock fix", "--notes", "why")...)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	b := (*reqs)[0].body
	if len(b) != 6 || b["vendor"] != "ghcr.io" || b["model"] != "acme/web" || b["index"] != artifactIndex ||
		b["reference"] != "ghcr.io/acme/web:1.4.0@"+artifactDigest || b["label"] != "Relock fix" || b["notes"] != "why" {
		t.Errorf("body: %+v", b)
	}
	assertContains(t, out, "Added ghcr.io/acme/web@"+artifactDigest+` as "1.4.0" to acme/thermostat`, "UUID: ca-1")

	out, err = execCmd(t, artifactIndex, releaseArgs(srv, "component-artifact", "add-image", "ghcr.io/acme/web:1.4.0",
		"--index", "-", "-o", "json")...)
	var got map[string]any
	if err != nil || json.Unmarshal([]byte(out), &got) != nil || got["uuid"] != "ca-1" {
		t.Errorf("json: %q (%v)", out, err)
	}
	if b := (*reqs)[1].body; b["index"] != artifactIndex || len(b) != 4 {
		t.Errorf("from stdin, body: %+v", b)
	}
}

func TestComponentArtifactAddImageRefuses(t *testing.T) {
	srv, reqs := releaseFake(t, nil)
	other := "sha256:" + strings.Repeat("0", 64)
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no image":        {nil, "image missing"},
		"bad image":       {[]string{"Acme/Web", "--index", "-"}, "invalid image"},
		"no index":        {[]string{"acme/web:1"}, "--index is required"},
		"missing file":    {[]string{"acme/web:1", "--index", filepath.Join(t.TempDir(), "none")}, "reading the image index"},
		"bad digest":      {[]string{"acme/web:1", "--index", "-", "--digest", "abc"}, `invalid --digest "abc"`},
		"two digests":     {[]string{"acme/web@" + other, "--index", "-", "--digest", artifactDigest}, "differ"},
		"digest mismatch": {[]string{"acme/web:1", "--index", "-", "--digest", other}, "exactly what the registry serves"},
	} {
		args := append([]string{"component-artifact", "add-image"}, tc.args...)
		if _, err := execCmd(t, artifactIndex, releaseArgs(srv, args...)...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", name, tc.want, err)
		}
	}
	if len(*reqs) != 0 {
		t.Errorf("nothing should be sent, got %+v", *reqs)
	}
}

func TestDeploymentReleaseCreateComponentArtifacts(t *testing.T) {
	srv, reqs := releaseFake(t, map[string]route{
		"POST " + releaseGroupPath + "/releases": {201, `{"data":` + releaseCmdJSON + `}`},
	})
	args := releaseArgs(srv, "deployment", "release", "create", "production", "--firmware", "fw-3", "--component-artifact", "ca-1")
	if _, err := execCmd(t, "", append(args, "--component-artifact", "ca-2")...); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	got, _ := (*reqs)[0].body["component_artifacts"].([]any)
	if len(got) != 2 || got[0] != "ca-1" || got[1] != "ca-2" {
		t.Errorf("body: %+v", (*reqs)[0].body)
	}
	if _, err := execCmd(t, "", append(args, "--component-artifact", "")...); err == nil ||
		!strings.Contains(err.Error(), "--component-artifact cannot be empty") {
		t.Errorf("want an empty-value error, got %v", err)
	}
}

func TestDeploymentReleaseShowComponentArtifacts(t *testing.T) {
	srv, _ := releaseFake(t, map[string]route{
		"GET " + releaseGroupPath + "/releases/3": {200, `{"data":{"number":3,"component_artifacts":[
			{"uuid":"ca-1","namespace":"container","vendor":"ghcr.io","model":"acme/web","key":"image_digest","version":"` + artifactDigest + `","label":"1.4.0"},
			{"uuid":"ca-2","namespace":"zigbee","vendor":"1286","model":"SNZB-02D","key":"firmware","version":"0x1006","label":null}]}}`},
	})
	out, err := execCmd(t, "", releaseArgs(srv, "deployment", "release", "show", "production", "3")...)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	assertContains(t, out, "Component artifacts:", "container ghcr.io/acme/web image_digest 1.4.0 ("+artifactDigest[:19]+") [ca-1]",
		"zigbee 1286/SNZB-02D firmware 0x1006 [ca-2]")
}

func TestComponentArtifactUpload(t *testing.T) {
	var form *multipart.Form
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
		}
		form = r.MultipartForm
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"data":{"uuid":"ca-3","namespace":"mcu","vendor":"raspberrypi","model":"rp2350","key":"bootloader","version":"1.5.0","label":"Spring","format":"uf2"}}`))
	}))
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "power.uf2")
	if err := os.WriteFile(file, []byte("contents"), 0o600); err != nil {
		t.Fatal(err)
	}

	args := releaseArgs(srv, "component-artifact", "upload", file, "--namespace", "mcu", "--vendor", "raspberrypi", "--model", "rp2350",
		"--key", "bootloader", "--version", "1.5.0", "--label", "Spring", "--notes", "why")
	out, err := execCmd(t, "", args...)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	for field, want := range map[string]string{"namespace": "mcu", "vendor": "raspberrypi", "model": "rp2350", "key": "bootloader",
		"version": "1.5.0", "label": "Spring", "notes": "why"} {
		if got := form.Value[field]; len(got) != 1 || got[0] != want {
			t.Errorf("%s = %v, want %q", field, got, want)
		}
	}
	if len(form.File["file"]) != 1 {
		t.Errorf("files: %+v", form.File)
	}
	assertContains(t, out, `Uploaded bootloader 1.5.0 ("Spring") of raspberrypi/rp2350 to acme/thermostat`, "UUID: ca-3")

	out, err = execCmd(t, "", append(args, "-o", "json")...)
	var got map[string]any
	if err != nil || json.Unmarshal([]byte(out), &got) != nil || got["uuid"] != "ca-3" {
		t.Errorf("json: %q (%v)", out, err)
	}
}

func TestComponentArtifactUploadRefuses(t *testing.T) {
	srv, reqs := releaseFake(t, nil)
	dir := t.TempDir()
	model := []string{"--namespace", "mcu", "--vendor", "raspberrypi", "--model", "rp2350"}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no file":       {model, "file path missing"},
		"no model":      {[]string{dir, "--namespace", "mcu", "--vendor", "raspberrypi"}, "--model are required"},
		"empty version": {append([]string{dir, "--version", ""}, model...), "--version cannot be empty"},
		"missing file":  {append([]string{filepath.Join(dir, "none")}, model...), "no such file"},
		"directory":     {append([]string{dir}, model...), "is a directory"},
	} {
		args := append([]string{"component-artifact", "upload"}, tc.args...)
		if _, err := execCmd(t, "", releaseArgs(srv, args...)...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", name, tc.want, err)
		}
	}
	if len(*reqs) != 0 {
		t.Errorf("nothing should be sent, got %+v", *reqs)
	}
}

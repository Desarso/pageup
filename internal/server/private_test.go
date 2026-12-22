package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/desarso/pageup/internal/api"
	pageclient "github.com/desarso/pageup/internal/client"
	"github.com/desarso/pageup/internal/protocol"
	"github.com/desarso/pageup/internal/sitebundle"
)

func readDownloadedFile(t *testing.T, client *pageclient.Client, id string) (*pageclient.DownloadedFile, string) {
	t.Helper()
	file, err := client.DownloadFile(context.Background(), id)
	if err != nil {
		t.Fatalf("DownloadFile(%s): %v", id, err)
	}
	defer file.Body.Close()
	body, err := io.ReadAll(file.Body)
	if err != nil {
		t.Fatal(err)
	}
	return file, string(body)
}

func readDownloadedPage(t *testing.T, client *pageclient.Client, id string) (*pageclient.DownloadedPage, []byte) {
	t.Helper()
	page, err := client.DownloadPage(context.Background(), id)
	if err != nil {
		t.Fatalf("DownloadPage(%s): %v", id, err)
	}
	defer page.Body.Close()
	body, err := io.ReadAll(page.Body)
	if err != nil {
		t.Fatal(err)
	}
	return page, body
}

func TestPrivateFileSharingAndAccessControl(t *testing.T) {
	environment := newTestEnvironment(t, 1<<20)
	defer environment.close()

	admin, err := pageclient.New(environment.config, "test")
	if err != nil {
		t.Fatal(err)
	}
	alice, aliceID := addUploadClient(t, admin, environment.server.URL, "Alice laptop")
	bob, bobID := addUploadClient(t, admin, environment.server.URL, "Bob desktop")
	carol, _ := addUploadClient(t, admin, environment.server.URL, "Carol phone")

	ctx := context.Background()
	contents := "top secret quarterly numbers"
	uploaded, err := alice.UploadFileWithAccess(ctx, "secret.txt", strings.NewReader(contents), &api.AccessRequest{
		Visibility: api.VisibilityPrivate,
	})
	if err != nil {
		t.Fatalf("private file upload: %v", err)
	}
	if !uploaded.Created || uploaded.Visibility != api.VisibilityPrivate || uploaded.AllowAllKeys || len(uploaded.SharedWith) != 0 {
		t.Fatalf("unexpected upload response: %#v", uploaded)
	}

	// Public URLs must return 404 without leaking the filename via redirect.
	for _, target := range []string{
		uploaded.URL,
		environment.server.URL + "/f/" + uploaded.ID,
		environment.server.URL + "/f/" + uploaded.ID + "/wrong.txt",
	} {
		response, _ := getFile(t, target, nil)
		if response.StatusCode != http.StatusNotFound {
			t.Fatalf("public GET %s = %d (location=%q), want 404", target, response.StatusCode, response.Header.Get("Location"))
		}
	}

	// Owner and admin can download; unshared users get 403.
	downloaded, body := readDownloadedFile(t, alice, uploaded.ID)
	if body != contents || downloaded.Name != "secret.txt" || downloaded.SHA256 != uploaded.SHA256 || downloaded.Visibility != api.VisibilityPrivate {
		t.Fatalf("alice download = %#v %q", downloaded, body)
	}
	_, adminBody := readDownloadedFile(t, admin, uploaded.ID)
	if adminBody != contents {
		t.Fatalf("admin body = %q", adminBody)
	}
	if _, err := bob.DownloadFile(ctx, uploaded.ID); apiErrorStatus(err) != http.StatusForbidden {
		t.Fatalf("bob download error = %v, want 403", err)
	}
	if _, err := bob.GetFileAccess(ctx, uploaded.ID); apiErrorStatus(err) != http.StatusForbidden {
		t.Fatalf("bob GetFileAccess error = %v, want 403", err)
	}
	if _, err := bob.SetFileAccess(ctx, uploaded.ID, api.AccessRequest{Visibility: api.VisibilityPublic}); apiErrorStatus(err) != http.StatusForbidden {
		t.Fatalf("bob SetFileAccess error = %v, want 403", err)
	}

	// Share with Bob by case-insensitive key name.
	access, err := alice.SetFileAccess(ctx, uploaded.ID, api.AccessRequest{
		Visibility:    api.VisibilityPrivate,
		AddRecipients: []string{"bob desktop"},
	})
	if err != nil {
		t.Fatalf("share with bob: %v", err)
	}
	if access.Visibility != api.VisibilityPrivate || access.OwnerKeyID != aliceID || len(access.SharedWith) != 1 || access.SharedWith[0].ID != bobID || access.SharedWith[0].Name != "Bob desktop" {
		t.Fatalf("unexpected access = %#v", access)
	}
	_, bobBody := readDownloadedFile(t, bob, uploaded.ID)
	if bobBody != contents {
		t.Fatalf("bob body = %q", bobBody)
	}
	if _, err := carol.DownloadFile(ctx, uploaded.ID); apiErrorStatus(err) != http.StatusForbidden {
		t.Fatalf("carol download error = %v, want 403", err)
	}

	// Updating content without access flags preserves privacy and recipients.
	updatedContents := "revision two secret"
	updated, err := alice.UpdateFile(ctx, uploaded.ID, "", strings.NewReader(updatedContents))
	if err != nil {
		t.Fatalf("update content: %v", err)
	}
	if !updated.Updated || updated.Visibility != api.VisibilityPrivate || !slices.Equal(updated.SharedWith, []string{bobID}) {
		t.Fatalf("update did not preserve access: %#v", updated)
	}
	if response, _ := getFile(t, uploaded.URL, nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("public GET after update = %d, want 404", response.StatusCode)
	}
	_, bobBody = readDownloadedFile(t, bob, uploaded.ID)
	if bobBody != updatedContents {
		t.Fatalf("bob updated body = %q", bobBody)
	}

	// Updating with identical content and new access ("all") updates access in place.
	teamUpdated, err := alice.UpdateFileWithAccess(ctx, uploaded.ID, "", strings.NewReader(updatedContents), &api.AccessRequest{
		Visibility: api.VisibilityPrivate,
		Recipients: []string{"all"},
	})
	if err != nil {
		t.Fatalf("update access to all: %v", err)
	}
	if !teamUpdated.Updated || !teamUpdated.AllowAllKeys || teamUpdated.Visibility != api.VisibilityPrivate {
		t.Fatalf("team update = %#v", teamUpdated)
	}
	_, carolBody := readDownloadedFile(t, carol, uploaded.ID)
	if carolBody != updatedContents {
		t.Fatalf("carol body = %q", carolBody)
	}
	if response, _ := getFile(t, uploaded.URL, nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("public GET for --to all = %d, want 404", response.StatusCode)
	}

	// Adding a specific recipient while all is enabled returns a clear 400 error.
	if _, err := alice.SetFileAccess(ctx, uploaded.ID, api.AccessRequest{
		AddRecipients: []string{bobID},
	}); apiErrorStatus(err) != http.StatusBadRequest {
		t.Fatalf("add while all error = %v, want 400", err)
	}

	// Narrow back to Bob only, then revoke Bob's key.
	narrowed, err := alice.SetFileAccess(ctx, uploaded.ID, api.AccessRequest{
		Visibility: api.VisibilityPrivate,
		Recipients: []string{bobID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if narrowed.AllowAllKeys || len(narrowed.SharedWith) != 1 || narrowed.SharedWith[0].ID != bobID {
		t.Fatalf("narrowed = %#v", narrowed)
	}
	if _, err := carol.DownloadFile(ctx, uploaded.ID); apiErrorStatus(err) != http.StatusForbidden {
		t.Fatalf("carol after narrow = %v, want 403", err)
	}
	if _, err := admin.RevokeKey(ctx, bobID); err != nil {
		t.Fatal(err)
	}
	if _, err := bob.DownloadFile(ctx, uploaded.ID); apiErrorStatus(err) != http.StatusUnauthorized {
		t.Fatalf("revoked bob download = %v, want 401", err)
	}

	// Owner can inspect and remove the revoked key ID cleanly.
	inspected, err := alice.GetFileAccess(ctx, uploaded.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(inspected.SharedWith) != 1 || inspected.SharedWith[0].ID != bobID || inspected.SharedWith[0].Name != "" {
		t.Fatalf("inspected with revoked key = %#v", inspected)
	}
	cleaned, err := alice.SetFileAccess(ctx, uploaded.ID, api.AccessRequest{
		RemoveRecipients: []string{bobID},
	})
	if err != nil {
		t.Fatalf("remove revoked key: %v", err)
	}
	if len(cleaned.SharedWith) != 0 || cleaned.Visibility != api.VisibilityPrivate {
		t.Fatalf("cleaned = %#v", cleaned)
	}

	// Flip to public and verify public access works again.
	publicAccess, err := alice.SetFileAccess(ctx, uploaded.ID, api.AccessRequest{
		Visibility: api.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if publicAccess.Visibility != api.VisibilityPublic {
		t.Fatalf("publicAccess = %#v", publicAccess)
	}
	response, publicBody := getFile(t, uploaded.URL, nil)
	if response.StatusCode != http.StatusOK || publicBody != updatedContents {
		t.Fatalf("public GET after making public = %d %q", response.StatusCode, publicBody)
	}
}

func TestPrivatePageAndSiteSharing(t *testing.T) {
	environment := newTestEnvironment(t, 1<<20)
	defer environment.close()

	admin, err := pageclient.New(environment.config, "test")
	if err != nil {
		t.Fatal(err)
	}
	alice, _ := addUploadClient(t, admin, environment.server.URL, "Alice laptop")
	bob, bobID := addUploadClient(t, admin, environment.server.URL, "Bob desktop")
	carol, _ := addUploadClient(t, admin, environment.server.URL, "Carol phone")

	ctx := context.Background()
	html := "<!doctype html><h1>Private Report</h1>"
	page, err := alice.UploadWithAccess(ctx, []byte(html), &api.AccessRequest{
		Visibility: api.VisibilityPrivate,
		Recipients: []string{bobID},
	})
	if err != nil {
		t.Fatalf("private page upload: %v", err)
	}
	if !page.Created || page.Visibility != api.VisibilityPrivate || !slices.Equal(page.SharedWith, []string{bobID}) {
		t.Fatalf("unexpected page upload: %#v", page)
	}
	if response, _ := getFile(t, page.URL, nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("public GET private page = %d, want 404", response.StatusCode)
	}
	downloaded, body := readDownloadedPage(t, bob, page.ID)
	if downloaded.Kind != "html" || downloaded.Visibility != api.VisibilityPrivate || string(body) != html {
		t.Fatalf("bob page download = %#v %q", downloaded, body)
	}
	if _, err := carol.DownloadPage(ctx, page.ID); apiErrorStatus(err) != http.StatusForbidden {
		t.Fatalf("carol page download = %v, want 403", err)
	}

	// Updating HTML without access flags preserves privacy.
	html2 := "<!doctype html><h1>Private Report v2</h1>"
	updated, err := alice.Update(ctx, page.ID, []byte(html2))
	if err != nil {
		t.Fatal(err)
	}
	if !updated.Updated || updated.Visibility != api.VisibilityPrivate || !slices.Equal(updated.SharedWith, []string{bobID}) {
		t.Fatalf("updated page = %#v", updated)
	}
	if response, _ := getFile(t, page.URL, nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("public GET private page v2 = %d, want 404", response.StatusCode)
	}

	// Multi-page private site shared with "all".
	root := t.TempDir()
	writeSiteFile(t, root, "index.html", "<h1>Private Site</h1>")
	writeSiteFile(t, root, "docs/index.html", "<h1>Private Docs</h1>")
	archive, err := sitebundle.Pack(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	siteResp, err := alice.UploadSiteWithAccess(ctx, archive, &api.AccessRequest{
		Visibility: api.VisibilityPrivate,
		Recipients: []string{"all"},
	})
	if err != nil {
		t.Fatalf("private site upload: %v", err)
	}
	if !siteResp.AllowAllKeys || siteResp.Visibility != api.VisibilityPrivate {
		t.Fatalf("private site resp = %#v", siteResp)
	}
	// Public URLs including without trailing slash must return 404 (no 308 redirect leak).
	for _, target := range []string{
		environment.server.URL + "/" + siteResp.ID,
		siteResp.URL,
		siteResp.URL + "docs/",
	} {
		if response, _ := getFile(t, target, nil); response.StatusCode != http.StatusNotFound {
			t.Fatalf("public GET private site %s = %d, want 404", target, response.StatusCode)
		}
	}

	siteDownload, siteBytes := readDownloadedPage(t, carol, siteResp.ID)
	if siteDownload.Kind != "site" || siteDownload.Visibility != api.VisibilityPrivate {
		t.Fatalf("carol site download = %#v", siteDownload)
	}
	parsed, err := sitebundle.Parse(siteBytes, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if string(parsed.Files["index.html"]) != "<h1>Private Site</h1>" || string(parsed.Files["docs/index.html"]) != "<h1>Private Docs</h1>" {
		t.Fatalf("unexpected site files: %#v", parsed.Files)
	}

	// Restrict site to owner only via share API.
	restricted, err := alice.SetPageAccess(ctx, siteResp.ID, api.AccessRequest{
		Visibility: api.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if restricted.AllowAllKeys || len(restricted.SharedWith) != 0 || restricted.Kind != "site" {
		t.Fatalf("restricted = %#v", restricted)
	}
	if _, err := carol.DownloadPage(ctx, siteResp.ID); apiErrorStatus(err) != http.StatusForbidden {
		t.Fatalf("carol after restrict = %v, want 403", err)
	}

	// Make site public and verify public serving works.
	if _, err := alice.SetPageAccess(ctx, siteResp.ID, api.AccessRequest{Visibility: api.VisibilityPublic}); err != nil {
		t.Fatal(err)
	}
	assertHTMLResponse(t, siteResp.URL+"docs/", "<h1>Private Docs</h1>")
}

func TestPrivateAccessSecurityInvariants(t *testing.T) {
	environment := newTestEnvironment(t, 1<<20)
	defer environment.close()

	admin, err := pageclient.New(environment.config, "test")
	if err != nil {
		t.Fatal(err)
	}
	alice, _ := addUploadClient(t, admin, environment.server.URL, "Shared Name")
	_, secondID := addUploadClient(t, admin, environment.server.URL, "Shared Name")

	ctx := context.Background()

	// Ambiguous name fails before storing anything; explicit key ID succeeds.
	if _, err := alice.UploadFileWithAccess(ctx, "a.txt", strings.NewReader("hi"), &api.AccessRequest{
		Visibility: api.VisibilityPrivate,
		Recipients: []string{"Shared Name"},
	}); apiErrorStatus(err) != http.StatusBadRequest {
		t.Fatalf("ambiguous name error = %v, want 400", err)
	}
	if entries := storedFileEntries(t, environment.dataDir); len(entries) != 0 {
		t.Fatalf("failed upload stored files: %v", entries)
	}
	if _, err := alice.UploadFileWithAccess(ctx, "a.txt", strings.NewReader("hi"), &api.AccessRequest{
		Visibility: api.VisibilityPrivate,
		Recipients: []string{secondID},
	}); err != nil {
		t.Fatalf("explicit key ID upload failed: %v", err)
	}

	// Tampering with X-Pageup-Access invalidates the Ed25519 signature.
	body := []byte("<h1>secret</h1>")
	origAccess, err := protocol.EncodeAccessHeader(api.AccessRequest{Visibility: api.VisibilityPrivate})
	if err != nil {
		t.Fatal(err)
	}
	tamperedAccess, err := protocol.EncodeAccessHeader(api.AccessRequest{Visibility: api.VisibilityPrivate, AllowAllKeys: true})
	if err != nil {
		t.Fatal(err)
	}
	nonce, _ := protocol.NewUUIDv7(environment.now)
	req, _ := http.NewRequest(http.MethodPost, environment.server.URL+"/api/private/pages", bytes.NewReader(body))
	req.Header.Set("Content-Type", "text/html")
	req.Header.Set(protocol.HeaderAccess, origAccess)
	protocol.SignRequest(req, environment.privateKey, nonce, body, environment.now)
	req.Header.Set(protocol.HeaderAccess, tamperedAccess)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tampered access header status = %d, want 401", resp.StatusCode)
	}

	// Stripping X-Pageup-Access after signing also fails signature verification.
	nonce2, _ := protocol.NewUUIDv7(environment.now)
	req2, _ := http.NewRequest(http.MethodPost, environment.server.URL+"/api/private/pages", bytes.NewReader(body))
	req2.Header.Set("Content-Type", "text/html")
	req2.Header.Set(protocol.HeaderAccess, origAccess)
	protocol.SignRequest(req2, environment.privateKey, nonce2, body, environment.now)
	req2.Header.Del(protocol.HeaderAccess)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("stripped access header status = %d, want 401", resp2.StatusCode)
	}

	// Sending X-Pageup-Access to plain /api/pages is rejected.
	nonce3, _ := protocol.NewUUIDv7(environment.now)
	req3, _ := http.NewRequest(http.MethodPost, environment.server.URL+"/api/pages", bytes.NewReader(body))
	req3.Header.Set("Content-Type", "text/html")
	req3.Header.Set(protocol.HeaderAccess, origAccess)
	protocol.SignRequest(req3, environment.privateKey, nonce3, body, environment.now)
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusBadRequest {
		t.Fatalf("access header on /api/pages status = %d, want 400", resp3.StatusCode)
	}

	// Corrupt page metadata fails closed (never serves as public).
	pubPage, err := admin.Upload(ctx, []byte("<h1>sensitive</h1>"))
	if err != nil {
		t.Fatal(err)
	}
	metaPath := filepath.Join(environment.dataDir, "pages", pubPage.ID+".json")
	if err := os.WriteFile(metaPath, []byte(`{"version":1,"id":"`+pubPage.ID+`","owner_key_id":"x","visibility":"unknown","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z","revision":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if resp, _ := getFile(t, pubPage.URL, nil); resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("corrupt page metadata public GET = %d, want 500", resp.StatusCode)
	}
}

func TestPrivateUploadFailsClosedAgainstOlderServer(t *testing.T) {
	// Simulate an older server that only knows /api/files/ and /api/pages and
	// returns 405 Method Not Allowed on unknown POST paths.
	oldServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.HasPrefix(request.URL.Path, "/api/private/") || strings.HasPrefix(request.URL.Path, "/api/access/") {
			writer.Header().Set("Allow", "GET")
			writeError(writer, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		t.Errorf("unexpected fallback to public endpoint: %s %s", request.Method, request.URL.Path)
		writer.WriteHeader(http.StatusOK)
	}))
	defer oldServer.Close()

	cfg, err := pageclient.GenerateConfig(oldServer.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	c, err := pageclient.New(cfg, "test")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, err = c.UploadFileWithAccess(ctx, "secret.pdf", strings.NewReader("secret"), &api.AccessRequest{
		Visibility: api.VisibilityPrivate,
	})
	if apiErrorStatus(err) != http.StatusMethodNotAllowed || !strings.Contains(err.Error(), "upgrade pageup-server") {
		t.Fatalf("old server file error = %v", err)
	}
	_, err = c.UploadWithAccess(ctx, []byte("<h1>secret</h1>"), &api.AccessRequest{
		Visibility: api.VisibilityPrivate,
	})
	if apiErrorStatus(err) != http.StatusMethodNotAllowed || !strings.Contains(err.Error(), "upgrade pageup-server") {
		t.Fatalf("old server page error = %v", err)
	}
}

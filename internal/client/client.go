package client

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/desarso/pageup/internal/api"
	"github.com/desarso/pageup/internal/protocol"
	"github.com/desarso/pageup/internal/sitebundle"
)

type Client struct {
	endpoint   *url.URL
	privateKey ed25519.PrivateKey
	httpClient *http.Client
	// transferClient has no overall timeout because file transfers can run
	// long; callers bound them with a context instead.
	transferClient *http.Client
	now            func() time.Time
	userAgent      string
}

type APIError struct {
	StatusCode int
	Message    string
}

func (err *APIError) Error() string {
	return fmt.Sprintf("server returned %d: %s", err.StatusCode, err.Message)
}

func New(config Config, version string) (*Client, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	endpoint, _ := url.Parse(strings.TrimRight(config.Endpoint, "/"))
	privateKey, _ := config.Private()
	return &Client{
		endpoint:       endpoint,
		privateKey:     privateKey,
		httpClient:     &http.Client{Timeout: 45 * time.Second, CheckRedirect: sameOriginRedirect},
		transferClient: &http.Client{CheckRedirect: sameOriginRedirect},
		now:            time.Now,
		userAgent:      "pageup/" + version,
	}, nil
}

func sameOriginRedirect(request *http.Request, via []*http.Request) error {
	origin := via[0].URL
	if request.URL.User != nil || !strings.EqualFold(request.URL.Scheme, origin.Scheme) ||
		!strings.EqualFold(request.URL.Host, origin.Host) {
		return http.ErrUseLastResponse
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

type DownloadedFile struct {
	Body        io.ReadCloser
	Name        string
	ContentType string
	Size        int64
	SHA256      string
	Visibility  string
}

type DownloadedPage struct {
	Body        io.ReadCloser
	Kind        string
	ContentType string
	Size        int64
	Visibility  string
}

func (client *Client) Upload(ctx context.Context, html []byte) (api.UploadResponse, error) {
	return client.UploadWithAccess(ctx, html, nil)
}

func (client *Client) UploadWithAccess(ctx context.Context, html []byte, access *api.AccessRequest) (api.UploadResponse, error) {
	var result api.UploadResponse
	path := "/api/pages"
	if access != nil {
		path = "/api/private/pages"
	}
	_, err := client.doSignedWithAccess(ctx, http.MethodPost, path, html, "text/html; charset=utf-8", access, &result)
	return result, err
}

func (client *Client) UploadSite(ctx context.Context, archive []byte) (api.UploadResponse, error) {
	return client.UploadSiteWithAccess(ctx, archive, nil)
}

func (client *Client) UploadSiteWithAccess(ctx context.Context, archive []byte, access *api.AccessRequest) (api.UploadResponse, error) {
	var result api.UploadResponse
	path := "/api/pages"
	if access != nil {
		path = "/api/private/pages"
	}
	_, err := client.doSignedWithAccess(ctx, http.MethodPost, path, archive, sitebundle.MediaType, access, &result)
	return result, err
}

func (client *Client) Update(ctx context.Context, id string, html []byte) (api.UploadResponse, error) {
	return client.UpdateWithAccess(ctx, id, html, nil)
}

func (client *Client) UpdateWithAccess(ctx context.Context, id string, html []byte, access *api.AccessRequest) (api.UploadResponse, error) {
	if !protocol.IsUUIDv7(id) {
		return api.UploadResponse{}, errors.New("page id must be a UUIDv7")
	}
	var result api.UploadResponse
	prefix := "/api/pages/"
	if access != nil {
		prefix = "/api/private/pages/"
	}
	_, err := client.doSignedWithAccess(ctx, http.MethodPut, prefix+url.PathEscape(id), html, "text/html; charset=utf-8", access, &result)
	return result, err
}

func (client *Client) UpdateSite(ctx context.Context, id string, archive []byte) (api.UploadResponse, error) {
	return client.UpdateSiteWithAccess(ctx, id, archive, nil)
}

func (client *Client) UpdateSiteWithAccess(ctx context.Context, id string, archive []byte, access *api.AccessRequest) (api.UploadResponse, error) {
	if !protocol.IsUUIDv7(id) {
		return api.UploadResponse{}, errors.New("page id must be a UUIDv7")
	}
	var result api.UploadResponse
	prefix := "/api/pages/"
	if access != nil {
		prefix = "/api/private/pages/"
	}
	_, err := client.doSignedWithAccess(ctx, http.MethodPut, prefix+url.PathEscape(id), archive, sitebundle.MediaType, access, &result)
	return result, err
}

// UploadFile streams content to a new hosted file published under name.
func (client *Client) UploadFile(ctx context.Context, name string, content io.ReadSeeker) (api.FileResponse, error) {
	return client.UploadFileWithAccess(ctx, name, content, nil)
}

// UploadFileWithAccess streams content to a new hosted file with an optional
// access policy. Non-nil access posts to /api/private/files/ so older servers
// fail closed instead of publishing the file publicly.
func (client *Client) UploadFileWithAccess(ctx context.Context, name string, content io.ReadSeeker, access *api.AccessRequest) (api.FileResponse, error) {
	var result api.FileResponse
	prefix := "/api/files/"
	if access != nil {
		prefix = "/api/private/files/"
	}
	err := client.doSignedStreamWithAccess(ctx, http.MethodPost, prefix+url.PathEscape(name), content, access, &result)
	return result, err
}

// UpdateFile replaces a hosted file's content at the same URL. An empty name
// keeps the current file name.
func (client *Client) UpdateFile(ctx context.Context, id, name string, content io.ReadSeeker) (api.FileResponse, error) {
	return client.UpdateFileWithAccess(ctx, id, name, content, nil)
}

func (client *Client) UpdateFileWithAccess(ctx context.Context, id, name string, content io.ReadSeeker, access *api.AccessRequest) (api.FileResponse, error) {
	if !protocol.IsUUIDv7(id) {
		return api.FileResponse{}, errors.New("file id must be a UUIDv7")
	}
	prefix := "/api/files/"
	if access != nil {
		prefix = "/api/private/files/"
	}
	path := prefix + url.PathEscape(id)
	if name != "" {
		path += "/" + url.PathEscape(name)
	}
	var result api.FileResponse
	err := client.doSignedStreamWithAccess(ctx, http.MethodPut, path, content, access, &result)
	return result, err
}

func (client *Client) DownloadFile(ctx context.Context, id string) (*DownloadedFile, error) {
	if !protocol.IsUUIDv7(id) {
		return nil, errors.New("file id must be a UUIDv7")
	}
	response, err := client.doSignedDownload(ctx, "/api/files/"+url.PathEscape(id))
	if err != nil {
		return nil, err
	}
	name := ""
	if raw := response.Header.Get(protocol.HeaderFileName); raw != "" {
		if unescaped, err := url.PathUnescape(raw); err == nil {
			name = unescaped
		}
	}
	return &DownloadedFile{
		Body:        response.Body,
		Name:        name,
		ContentType: response.Header.Get("Content-Type"),
		Size:        response.ContentLength,
		SHA256:      response.Header.Get(protocol.HeaderFileSHA256),
		Visibility:  response.Header.Get(protocol.HeaderVisibility),
	}, nil
}

func (client *Client) DownloadPage(ctx context.Context, id string) (*DownloadedPage, error) {
	if !protocol.IsUUIDv7(id) {
		return nil, errors.New("page id must be a UUIDv7")
	}
	response, err := client.doSignedDownload(ctx, "/api/pages/"+url.PathEscape(id))
	if err != nil {
		return nil, err
	}
	kind := response.Header.Get(protocol.HeaderPageKind)
	if kind == "" {
		if strings.HasPrefix(response.Header.Get("Content-Type"), sitebundle.MediaType) {
			kind = "site"
		} else {
			kind = "html"
		}
	}
	return &DownloadedPage{
		Body:        response.Body,
		Kind:        kind,
		ContentType: response.Header.Get("Content-Type"),
		Size:        response.ContentLength,
		Visibility:  response.Header.Get(protocol.HeaderVisibility),
	}, nil
}

func (client *Client) GetFileAccess(ctx context.Context, id string) (api.AccessResponse, error) {
	if !protocol.IsUUIDv7(id) {
		return api.AccessResponse{}, errors.New("file id must be a UUIDv7")
	}
	var result api.AccessResponse
	_, err := client.doSigned(ctx, http.MethodGet, "/api/access/files/"+url.PathEscape(id), nil, "", &result)
	return result, err
}

func (client *Client) SetFileAccess(ctx context.Context, id string, input api.AccessRequest) (api.AccessResponse, error) {
	if !protocol.IsUUIDv7(id) {
		return api.AccessResponse{}, errors.New("file id must be a UUIDv7")
	}
	body, err := json.Marshal(input)
	if err != nil {
		return api.AccessResponse{}, err
	}
	var result api.AccessResponse
	_, err = client.doSigned(ctx, http.MethodPut, "/api/access/files/"+url.PathEscape(id), body, "application/json", &result)
	return result, err
}

func (client *Client) GetPageAccess(ctx context.Context, id string) (api.AccessResponse, error) {
	if !protocol.IsUUIDv7(id) {
		return api.AccessResponse{}, errors.New("page id must be a UUIDv7")
	}
	var result api.AccessResponse
	_, err := client.doSigned(ctx, http.MethodGet, "/api/access/pages/"+url.PathEscape(id), nil, "", &result)
	return result, err
}

func (client *Client) SetPageAccess(ctx context.Context, id string, input api.AccessRequest) (api.AccessResponse, error) {
	if !protocol.IsUUIDv7(id) {
		return api.AccessResponse{}, errors.New("page id must be a UUIDv7")
	}
	body, err := json.Marshal(input)
	if err != nil {
		return api.AccessResponse{}, err
	}
	var result api.AccessResponse
	_, err = client.doSigned(ctx, http.MethodPut, "/api/access/pages/"+url.PathEscape(id), body, "application/json", &result)
	return result, err
}

func (client *Client) DeleteFile(ctx context.Context, id string) (api.FileResponse, error) {
	if !protocol.IsUUIDv7(id) {
		return api.FileResponse{}, errors.New("file id must be a UUIDv7")
	}
	var result api.FileResponse
	_, err := client.doSigned(ctx, http.MethodDelete, "/api/files/"+url.PathEscape(id), nil, "", &result)
	return result, err
}

func (client *Client) AddKey(ctx context.Context, input api.AddKeyRequest) (api.Key, error) {
	body, err := json.Marshal(input)
	if err != nil {
		return api.Key{}, err
	}
	var result api.Key
	_, err = client.doSigned(ctx, http.MethodPost, "/api/keys", body, "application/json", &result)
	return result, err
}

func (client *Client) ListKeys(ctx context.Context) ([]api.Key, error) {
	var result api.KeyListResponse
	_, err := client.doSigned(ctx, http.MethodGet, "/api/keys", nil, "", &result)
	return result.Keys, err
}

func (client *Client) RevokeKey(ctx context.Context, id string) (api.Key, error) {
	var result api.Key
	_, err := client.doSigned(ctx, http.MethodDelete, "/api/keys/"+url.PathEscape(id), nil, "", &result)
	return result, err
}

func (client *Client) WhoAmI(ctx context.Context) (api.Key, error) {
	var result api.WhoAmIResponse
	_, err := client.doSigned(ctx, http.MethodGet, "/api/whoami", nil, "", &result)
	return result.Key, err
}

func (client *Client) Health(ctx context.Context) (map[string]string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, client.endpoint.String()+"/health", nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", client.userAgent)
	response, err := client.httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, decodeAPIError(response)
	}
	var result map[string]string
	if err := decodeJSON(response.Body, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func (client *Client) doSigned(ctx context.Context, method, path string, body []byte, contentType string, output any) (string, error) {
	return client.doSignedWithAccess(ctx, method, path, body, contentType, nil, output)
}

func (client *Client) doSignedWithAccess(ctx context.Context, method, path string, body []byte, contentType string, access *api.AccessRequest, output any) (string, error) {
	nonce, err := protocol.NewUUIDv7(client.now())
	if err != nil {
		return "", err
	}
	request, err := http.NewRequestWithContext(ctx, method, client.endpoint.String()+path, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	if access != nil {
		encoded, err := protocol.EncodeAccessHeader(access)
		if err != nil {
			return "", err
		}
		request.Header.Set(protocol.HeaderAccess, encoded)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", client.userAgent)
	protocol.SignRequest(request, client.privateKey, nonce, body, client.now())
	response, err := client.httpClient.Do(request)
	if err != nil {
		return nonce, err
	}
	return nonce, decodeResponse(response, path, output)
}

func (client *Client) doSignedDownload(ctx context.Context, path string) (*http.Response, error) {
	nonce, err := protocol.NewUUIDv7(client.now())
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, client.endpoint.String()+path, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", client.userAgent)
	protocol.SignRequest(request, client.privateKey, nonce, nil, client.now())
	response, err := client.transferClient.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		defer response.Body.Close()
		return nil, decodeAPIErrorForPath(response, path)
	}
	return response, nil
}

// doSignedStreamWithAccess hashes content, then streams it with the hash in a
// signed header so neither side holds the whole body in memory.
func (client *Client) doSignedStreamWithAccess(ctx context.Context, method, path string, content io.ReadSeeker, access *api.AccessRequest, output any) error {
	hash := sha256.New()
	size, err := io.Copy(hash, content)
	if err != nil {
		return err
	}
	if _, err := content.Seek(0, io.SeekStart); err != nil {
		return err
	}
	nonce, err := protocol.NewUUIDv7(client.now())
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, method, client.endpoint.String()+path, nil)
	if err != nil {
		return err
	}
	if size > 0 {
		request.Body = io.NopCloser(content)
		request.GetBody = func() (io.ReadCloser, error) {
			if _, err := content.Seek(0, io.SeekStart); err != nil {
				return nil, err
			}
			return io.NopCloser(content), nil
		}
		request.ContentLength = size
		// Wait briefly for the server to accept the signature before sending
		// a large body it would reject.
		request.Header.Set("Expect", "100-continue")
	}
	if access != nil {
		encoded, err := protocol.EncodeAccessHeader(access)
		if err != nil {
			return err
		}
		request.Header.Set(protocol.HeaderAccess, encoded)
	}
	bodyHash := hex.EncodeToString(hash.Sum(nil))
	request.Header.Set("Content-Type", "application/octet-stream")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", client.userAgent)
	request.Header.Set(protocol.HeaderContentSHA256, bodyHash)
	protocol.SignRequestHash(request, client.privateKey, nonce, bodyHash, client.now())
	response, err := client.transferClient.Do(request)
	if err != nil {
		return err
	}
	return decodeResponse(response, path, output)
}

func decodeResponse(response *http.Response, path string, output any) error {
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return decodeAPIErrorForPath(response, path)
	}
	if output != nil {
		return decodeJSON(response.Body, output)
	}
	return nil
}

func decodeAPIErrorForPath(response *http.Response, path string) error {
	err := decodeAPIError(response)
	if apiErr, ok := err.(*APIError); ok && apiErr.StatusCode == http.StatusMethodNotAllowed {
		if strings.HasPrefix(path, "/api/private/") || strings.HasPrefix(path, "/api/access/") {
			apiErr.Message = "server does not support private sharing (upgrade pageup-server)"
		}
	}
	return err
}

func decodeAPIError(response *http.Response) error {
	var result api.ErrorResponse
	if err := decodeJSON(response.Body, &result); err != nil || result.Error == "" {
		result.Error = http.StatusText(response.StatusCode)
	}
	return &APIError{StatusCode: response.StatusCode, Message: result.Error}
}

func decodeJSON(reader io.Reader, output any) error {
	decoder := json.NewDecoder(io.LimitReader(reader, 2<<20))
	if err := decoder.Decode(output); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("server returned an empty response")
		}
		return fmt.Errorf("decode server response: %w", err)
	}
	return nil
}

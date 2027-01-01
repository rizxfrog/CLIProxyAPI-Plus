package helps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
	log "github.com/sirupsen/logrus"
)

const (
	traeImagePlace  = "/api/ide/v1/get_resource_upload_url"
	traeImageCommit = "/api/ide/v1/commit_resource_upload_result"
)

type traeImageKey struct {
	base           string
	account, image [sha256.Size]byte
}

type traeImageRef struct {
	id      string
	expires time.Time
}

// Tool continuations often repeat the same inline image. Never keep its bytes
// or the account token, or reuse a resource across gateways or credentials.
var traeImageRefs = NewBoundedLRU[traeImageKey, traeImageRef](500)

type traeImageError struct {
	status  int
	message string
	retry   *time.Duration
}

func (e *traeImageError) Error() string              { return "trae: image upload: " + e.message }
func (e *traeImageError) StatusCode() int            { return e.status }
func (e *traeImageError) RetryAfter() *time.Duration { return e.retry }

// UploadTraeImage returns the resource ID used by a V5 input message. base is
// the account's trusted upload API, not the storage location returned by it.
// Pass the proxy-aware client before decoration so storage can pin its TLS peer.
func UploadTraeImage(ctx context.Context, client *http.Client, base string, headers http.Header, mime string, data []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	mime = strings.ToLower(mime)
	if mime == "image/jpg" {
		mime = "image/jpeg"
	}
	ext := map[string]string{"image/jpeg": "jpg", "image/png": "png", "image/webp": "webp", "image/gif": "gif"}[mime]
	if ext == "" || len(data) == 0 {
		return "", &traeImageError{status: http.StatusBadRequest, message: "empty or unsupported image"}
	}
	base = strings.TrimRight(base, "/")
	origin, err := url.Parse(base)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil || strings.ContainsAny(base, "?#") {
		return "", &traeImageError{status: http.StatusBadGateway, message: "invalid upload API"}
	}
	account := headers.Get("Authorization")
	if account == "" {
		account = headers.Get("X-Ide-Token")
	}
	var key traeImageKey
	if account != "" {
		key = traeImageKey{base, sha256.Sum256([]byte(account)), sha256.Sum256(data)}
		if cached, ok := traeImageRefs.Get(key); ok && time.Now().Before(cached.expires) {
			return cached.id, ctx.Err()
		}
	}

	api := *client
	api.Jar = nil
	api.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	control := httptransport.Decorate(ctx, &api)
	target := ojson.NewDocString(`{"biz_type":"image"}`)
	if err = target.Set("targets", []string{uuid.NewString() + "." + ext}); err != nil {
		return "", err
	}
	place, err := traeImagePost(ctx, control, base+traeImagePlace, headers, target)
	if err != nil {
		return "", err
	}
	// Trae returns these fields either at the top level or in a result
	// envelope. Session metadata may remain outside the envelope.
	var nested ojson.Result
	for _, name := range []string{"Result", "result", "data"} {
		if nested = place.Get(name); nested.IsObject() {
			break
		}
	}
	field := func(name string) ojson.Result {
		if v := nested.Get(name); v.Exists() {
			return v
		}
		return place.Get(name)
	}
	store := field("store_infos").Get("0")
	oid := store.Get("store_uri")
	host := field("upload_hosts")
	if host.IsArray() {
		host = host.Get("0")
	}
	if host.Type != ojson.String || oid.Type != ojson.String || host.String() == "" || oid.String() == "" {
		return "", &traeImageError{status: http.StatusBadGateway, message: "missing storage location"}
	}
	if err = traeImagePut(ctx, &api, host.String(), oid.String(), store.Get("auth").String(), mime, data); err != nil {
		return "", err
	}
	doc := ojson.NewDocString(`{"biz_type":"image"}`)
	oids := []string{oid.String()}
	if err = doc.Set("oids", oids); err != nil {
		return "", err
	}
	if err = doc.Set("success_oids", oids); err != nil {
		return "", err
	}
	if session := field("session_key"); session.Exists() {
		if err = doc.Set("session_key", session.String()); err != nil {
			return "", err
		}
	}
	// A successful PUT owns the resource. Commit may rename it, but a
	// failed acknowledgement does not invalidate it. Never swallow cancellation.
	done, _ := traeImagePost(ctx, control, base+traeImageCommit, headers, doc)
	if err = ctx.Err(); err != nil {
		return "", err
	}
	id := traeImageOverride(done, 0)
	if id == "" {
		id = traeImageOverride(place, 0)
	}
	if id == "" {
		id = oid.String()
	}
	if account != "" {
		id = strings.Clone(id) // Do not retain the response containing the storage key.
		traeImageRefs.Set(key, traeImageRef{id, time.Now().Add(time.Hour)})
	}
	return id, nil
}

func traeImageOverride(v ojson.Result, depth int) string {
	// Bound repeated scans of deeply nested, untrusted response objects.
	if depth > 64 || (!v.IsObject() && !v.IsArray()) {
		return ""
	}
	if id := v.Get("override_resource_id"); id.Type == ojson.String && id.String() != "" {
		return id.String()
	}
	var id string
	v.ForEach(func(_, child ojson.Result) bool {
		id = traeImageOverride(child, depth+1)
		return id == ""
	})
	return id
}

func traeImagePost(ctx context.Context, client *http.Client, endpoint string, headers http.Header, doc *ojson.Doc) (ojson.Result, error) {
	if err := ctx.Err(); err != nil {
		return ojson.Result{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(doc.Bytes()))
	if err != nil {
		return ojson.Result{}, &traeImageError{status: http.StatusBadGateway, message: "invalid upload API"}
	}
	for name, values := range headers {
		name = http.CanonicalHeaderKey(name)
		switch name {
		case "X-Request-Pin", "X-Requested-At", "X-Requested-At-Ms", "Referer", "X-Trae-Exec-Review-Capability",
			"X-Ahanet-Timeout", "X-Lscbd-Aid", "X-Lscbd-Platform", "X-Ss-Dp", "X-Tt-Trace-Id",
			"Accept-Encoding", "Content-Encoding", "Content-Length":
			continue
		}
		req.Header[name] = values
	}
	h := req.Header
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json")
	h.Set("X-Request-Id", "req_"+uuid.NewString())
	h.Set("X-Trae-Request-Id", uuid.NewString())
	h.Set("Request-Traffic-Type", "prod")
	if channel := h.Get("Package-Type"); channel != "" {
		h.Set("X-Plugin-Channel", channel)
	}
	if token := h.Get("X-Ide-Token"); token != "" {
		h.Set("X-Cloudide-Token", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return ojson.Result{}, traeImageFailure(ctx, "upload API request failed")
	}
	defer closeTraeImageBody(resp.Body)
	if resp.StatusCode >= 400 {
		return ojson.Result{}, &traeImageError{
			status: resp.StatusCode, message: fmt.Sprintf("upload API HTTP %d", resp.StatusCode),
			retry: parseRetryAfterHeaderDuration(resp.Header, time.Now(), false),
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ojson.Result{}, traeImageFailure(ctx, "unexpected upload API status")
	}
	const maxReply = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil || len(raw) > maxReply || !ojson.ValidBytes(raw) {
		return ojson.Result{}, traeImageFailure(ctx, "invalid upload API response")
	}
	return ojson.ParseBytes(raw), nil
}

func traeImageFailure(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return &traeImageError{status: http.StatusBadGateway, message: message}
}

func closeTraeImageBody(body io.ReadCloser) {
	if err := body.Close(); err != nil {
		log.Debug("trae: failed to close image upload response")
	}
}

func traeImagePut(ctx context.Context, client *http.Client, host, oid, auth, mime string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !strings.Contains(host, "://") {
		host = "https://" + host
	}
	unsafe := &traeImageError{status: http.StatusBadGateway, message: "unsafe storage location"}
	u, err := url.Parse(host)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" ||
		(u.Port() != "" && u.Port() != "443") || (u.Path != "" && u.Path != "/") ||
		strings.ContainsAny(host, "?#%") || strings.ContainsAny(oid, "?#\\") ||
		strings.HasPrefix(oid, "/") || strings.Contains(oid, "://") {
		return unsafe
	}
	name := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if name == "localhost" || strings.HasSuffix(name, ".localhost") || strings.HasSuffix(name, ".local") {
		return unsafe
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "https://"+u.Host+"/"+oid, bytes.NewReader(data))
	if err != nil {
		return unsafe
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", name)
	if err != nil || len(ips) == 0 {
		return traeImageFailure(ctx, "storage address lookup failed")
	}
	for _, ip := range ips {
		if !loomyPublicIP(ip.Unmap()) {
			return unsafe
		}
	}
	// Pin the validated address even for CONNECT proxies, retaining the
	// signed Host and TLS server name. Do not inherit client certificates.
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	original, ok := transport.(*http.Transport)
	if !ok {
		return traeImageFailure(ctx, "storage requires a pinnable transport")
	}
	tr := original.Clone()
	tr.DisableKeepAlives = true
	tr.DialTLS = nil
	tr.DialTLSContext = nil
	tr.TLSClientConfig = &tls.Config{ServerName: name}
	req.URL.Host = net.JoinHostPort(ips[0].Unmap().String(), "443")
	storage := *client
	storage.Transport = tr
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", mime)
	req.Header.Set("Content-CRC32", fmt.Sprintf("%08x", crc32.ChecksumIEEE(data)))
	resp, err := httptransport.Decorate(ctx, &storage).Do(req)
	if err != nil {
		return traeImageFailure(ctx, "storage request failed")
	}
	defer closeTraeImageBody(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// The credential here is a one-off storage grant, not a Trae login.
		return traeImageFailure(ctx, fmt.Sprintf("storage HTTP %d", resp.StatusCode))
	}
	return ctx.Err()
}

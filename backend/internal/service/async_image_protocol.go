package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	AsyncImageDialectBB = "bb"
	AsyncImageDialectSC = "sc"

	AsyncImageKindText = "text_to_image"
	AsyncImageKindEdit = "image_to_image"

	defaultAsyncImageReferenceMaxBytes     = int64(32 << 20)
	defaultAsyncImageReferenceMaxPixels    = int64(80_000_000)
	defaultAsyncImageReferenceTimeout      = 30 * time.Second
	defaultAsyncImageReferenceMaxRedirects = 3
)

// AsyncImageInputPart preserves the order of text and reference-image parts in
// downstream BB requests. SC requests are normalized to images followed by text.
type AsyncImageInputPart struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	URL  string `json:"url,omitempty"`
}

// AsyncImageNormalizedRequest is the internal request shared by the BB and SC
// dialects. It is not exposed as a public wire format.
type AsyncImageNormalizedRequest struct {
	Dialect     string                `json:"dialect"`
	Platform    string                `json:"platform"`
	Kind        string                `json:"kind"`
	Model       string                `json:"model"`
	Prompt      string                `json:"prompt"`
	ImageSize   string                `json:"image_size,omitempty"`
	AspectRatio string                `json:"aspect_ratio,omitempty"`
	Parts       []AsyncImageInputPart `json:"parts"`
	SourcePath  string                `json:"source_path"`
}

func (r *AsyncImageNormalizedRequest) ReferenceCount() int {
	if r == nil {
		return 0
	}
	count := 0
	for _, part := range r.Parts {
		if part.Type == "image_url" && strings.TrimSpace(part.URL) != "" {
			count++
		}
	}
	return count
}

// AsyncImageModelReferenceLimit returns the known per-model reference-image
// limit. A zero result means the model is not covered by the local capability
// table and callers should fall back to their configured global guardrail.
func AsyncImageModelReferenceLimit(platform, model string) int {
	if !strings.EqualFold(strings.TrimSpace(platform), PlatformGemini) {
		return 0
	}
	return maxBatchImageReferenceImagesForModel(model)
}

type bbGeminiRequest struct {
	Model     string            `json:"model"`
	Stream    bool              `json:"stream"`
	Messages  []bbGeminiMessage `json:"messages"`
	ExtraBody struct {
		Google struct {
			ImageConfig struct {
				ImageSize   string `json:"image_size"`
				AspectRatio string `json:"aspect_ratio"`
			} `json:"image_config"`
		} `json:"google"`
	} `json:"extra_body"`
}

type bbGeminiMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type bbGeminiContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL struct {
		URL string `json:"url"`
	} `json:"image_url"`
}

// ParseBBGeminiImageRequest validates the downstream BB Chat Completions
// dialect without changing the legacy /v1/chat/completions parser.
func ParseBBGeminiImageRequest(body []byte, sourcePath string) (*AsyncImageNormalizedRequest, error) {
	var in bbGeminiRequest
	if len(bytes.TrimSpace(body)) == 0 || json.Unmarshal(body, &in) != nil {
		return nil, errors.New("invalid JSON request body")
	}
	model := strings.TrimSpace(in.Model)
	if model == "" {
		return nil, errors.New("model is required")
	}
	if in.Stream {
		return nil, errors.New("stream must be false for asynchronous image generation")
	}
	if len(in.Messages) == 0 {
		return nil, errors.New("messages must contain at least one user message")
	}

	parts := make([]AsyncImageInputPart, 0, len(in.Messages)*2)
	promptParts := make([]string, 0, len(in.Messages))
	userMessages := 0
	for _, message := range in.Messages {
		if strings.TrimSpace(strings.ToLower(message.Role)) != "user" {
			return nil, fmt.Errorf("unsupported message role %q; only user messages are accepted", message.Role)
		}
		userMessages++
		messageParts, texts, err := parseBBGeminiContent(message.Content)
		if err != nil {
			return nil, err
		}
		parts = append(parts, messageParts...)
		promptParts = append(promptParts, texts...)
	}
	if userMessages == 0 {
		return nil, errors.New("messages must contain at least one user message")
	}
	prompt := strings.TrimSpace(strings.Join(promptParts, "\n"))
	if prompt == "" {
		return nil, errors.New("a non-empty text prompt is required")
	}

	size, ratio, err := normalizeAsyncGeminiDimensions(
		in.ExtraBody.Google.ImageConfig.ImageSize,
		in.ExtraBody.Google.ImageConfig.AspectRatio,
	)
	if err != nil {
		return nil, err
	}
	kind := AsyncImageKindText
	if countAsyncImageReferences(parts) > 0 {
		kind = AsyncImageKindEdit
	}
	return &AsyncImageNormalizedRequest{
		Dialect:     AsyncImageDialectBB,
		Platform:    PlatformGemini,
		Kind:        kind,
		Model:       model,
		Prompt:      prompt,
		ImageSize:   size,
		AspectRatio: ratio,
		Parts:       parts,
		SourcePath:  strings.TrimSpace(sourcePath),
	}, nil
}

func parseBBGeminiContent(raw json.RawMessage) ([]AsyncImageInputPart, []string, error) {
	if len(raw) == 0 {
		return nil, nil, errors.New("message content is required")
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		text = strings.TrimSpace(text)
		if text == "" {
			return nil, nil, errors.New("message content must not be empty")
		}
		return []AsyncImageInputPart{{Type: "text", Text: text}}, []string{text}, nil
	}

	var inputParts []bbGeminiContentPart
	if json.Unmarshal(raw, &inputParts) != nil || len(inputParts) == 0 {
		return nil, nil, errors.New("message content must be a string or a non-empty content array")
	}
	parts := make([]AsyncImageInputPart, 0, len(inputParts))
	texts := make([]string, 0, len(inputParts))
	for _, part := range inputParts {
		switch strings.TrimSpace(strings.ToLower(part.Type)) {
		case "text":
			value := strings.TrimSpace(part.Text)
			if value == "" {
				return nil, nil, errors.New("text content part must not be empty")
			}
			parts = append(parts, AsyncImageInputPart{Type: "text", Text: value})
			texts = append(texts, value)
		case "image_url":
			value := strings.TrimSpace(part.ImageURL.URL)
			if value == "" {
				return nil, nil, errors.New("image_url.url is required")
			}
			parts = append(parts, AsyncImageInputPart{Type: "image_url", URL: value})
		default:
			return nil, nil, fmt.Errorf("unsupported content part type %q", part.Type)
		}
	}
	return parts, texts, nil
}

type scImageRequest struct {
	Model       string   `json:"model"`
	Prompt      string   `json:"prompt"`
	ImageURLs   []string `json:"image_urls"`
	Resolution  string   `json:"resolution"`
	AspectRatio string   `json:"aspect_ratio"`
	// Size is a client-friendly alias:
	// - ratio strings like "3:2" map to aspect_ratio
	// - pixel dimensions like "1080x1350" map to their supported aspect ratio
	// - tier strings like "2K" map to resolution when resolution is empty
	Size string `json:"size"`
}

// ParseSCGeminiImageRequest validates the SC image-generation dialect. SC is
// intentionally Gemini-only in the first release.
func ParseSCGeminiImageRequest(body []byte, sourcePath string) (*AsyncImageNormalizedRequest, error) {
	var in scImageRequest
	if len(bytes.TrimSpace(body)) == 0 || json.Unmarshal(body, &in) != nil {
		return nil, errors.New("invalid JSON request body")
	}
	model := strings.TrimSpace(in.Model)
	prompt := strings.TrimSpace(in.Prompt)
	if model == "" {
		return nil, errors.New("model is required")
	}
	if prompt == "" {
		return nil, errors.New("prompt is required")
	}

	parts := make([]AsyncImageInputPart, 0, len(in.ImageURLs)+1)
	for _, rawURL := range in.ImageURLs {
		value := strings.TrimSpace(rawURL)
		if value == "" {
			return nil, errors.New("image_urls must not contain empty values")
		}
		parts = append(parts, AsyncImageInputPart{Type: "image_url", URL: value})
	}
	parts = append(parts, AsyncImageInputPart{Type: "text", Text: prompt})

	resolution, aspectRatio := resolveSCGeminiDimensionAliases(in.Resolution, in.AspectRatio, in.Size)
	size, ratio, err := normalizeAsyncGeminiDimensions(resolution, aspectRatio)
	if err != nil {
		return nil, err
	}
	kind := AsyncImageKindText
	if len(in.ImageURLs) > 0 {
		kind = AsyncImageKindEdit
	}
	return &AsyncImageNormalizedRequest{
		Dialect:     AsyncImageDialectSC,
		Platform:    PlatformGemini,
		Kind:        kind,
		Model:       model,
		Prompt:      prompt,
		ImageSize:   size,
		AspectRatio: ratio,
		Parts:       parts,
		SourcePath:  strings.TrimSpace(sourcePath),
	}, nil
}

func resolveSCGeminiDimensionAliases(resolution, aspectRatio, size string) (string, string) {
	resolution = strings.TrimSpace(resolution)
	aspectRatio = strings.TrimSpace(aspectRatio)
	size = strings.TrimSpace(size)
	if size == "" {
		return resolution, aspectRatio
	}
	upper := strings.ToUpper(size)
	switch upper {
	case "0.5K", "1K", "2K", "4K":
		if resolution == "" {
			resolution = size
		}
	default:
		if aspectRatio == "" {
			aspectRatio = normalizeSCGeminiPixelSizeAspectRatio(size)
		}
	}
	return resolution, aspectRatio
}

// normalizeSCGeminiPixelSizeAspectRatio translates client-friendly WxH input
// into the ratio accepted by Gemini. Gemini does not accept arbitrary pixel
// output dimensions, so the pixel values select an aspect ratio only.
func normalizeSCGeminiPixelSizeAspectRatio(size string) string {
	value := strings.NewReplacer("*", "x", "X", "x", "\u00d7", "x").Replace(strings.TrimSpace(size))
	width, height, ok := parseImageBillingDimensions(value)
	if !ok {
		return size
	}
	return canonicalAsyncGeminiAspectRatio(width, height)
}

func greatestCommonDivisor(left, right int) int {
	for right != 0 {
		left, right = right, left%right
	}
	return left
}

func canonicalAsyncGeminiAspectRatio(width, height int) string {
	gcd := greatestCommonDivisor(width, height)
	if gcd == 0 {
		return ""
	}
	width, height = width/gcd, height/gcd
	// Gemini names the ultrawide 7:3 ratio as 21:9. Preserve that canonical
	// spelling so equivalent pixel sizes such as 2520x1080 are accepted.
	if width == 7 && height == 3 {
		return "21:9"
	}
	// Symmetric ultra-tall: 3:7 → 9:21.
	if width == 3 && height == 7 {
		return "9:21"
	}
	return strconv.Itoa(width) + ":" + strconv.Itoa(height)
}

func normalizeAsyncGeminiAspectRatio(raw string) string {
	ratio := strings.ToLower(strings.TrimSpace(raw))
	if ratio == "自动" {
		return "auto"
	}
	parts := strings.Split(ratio, ":")
	if len(parts) != 2 {
		return ratio
	}
	width, widthErr := strconv.Atoi(strings.TrimSpace(parts[0]))
	height, heightErr := strconv.Atoi(strings.TrimSpace(parts[1]))
	if widthErr != nil || heightErr != nil || width <= 0 || height <= 0 {
		return ratio
	}
	return canonicalAsyncGeminiAspectRatio(width, height)
}

func normalizeAsyncGeminiDimensions(rawSize, rawRatio string) (string, string, error) {
	size := strings.ToUpper(strings.TrimSpace(rawSize))
	if size != "" && size != "0.5K" && size != "1K" && size != "2K" && size != "4K" {
		return "", "", fmt.Errorf("unsupported_image_dimensions: unsupported image size %q", rawSize)
	}

	ratio := normalizeAsyncGeminiAspectRatio(rawRatio)
	if ratio == "auto" {
		// auto means omit upstream aspectRatio and lets the model decide.
		return size, "", nil
	}
	if ratio == "" {
		return size, "", nil
	}
	allowed := map[string]struct{}{
		"1:1": {}, "2:3": {}, "3:2": {}, "3:4": {}, "4:3": {},
		"4:5": {}, "5:4": {}, "9:16": {}, "16:9": {}, "21:9": {}, "9:21": {},
	}
	if _, ok := allowed[ratio]; !ok {
		return "", "", fmt.Errorf("unsupported_image_dimensions: unsupported aspect ratio %q", rawRatio)
	}
	return size, ratio, nil
}

func countAsyncImageReferences(parts []AsyncImageInputPart) int {
	count := 0
	for _, part := range parts {
		if part.Type == "image_url" && strings.TrimSpace(part.URL) != "" {
			count++
		}
	}
	return count
}

type AsyncImageReference struct {
	MIMEType string `json:"mime_type"`
	Data     []byte `json:"-"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	SHA256   string `json:"sha256"`
}

type AsyncImageReferenceDownloadError struct {
	Phase      string
	StatusCode int
	RetryAfter time.Duration
	Err        error
}

func (e *AsyncImageReferenceDownloadError) Error() string {
	if e == nil {
		return "reference image download failed"
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("download reference image: unexpected HTTP status %d", e.StatusCode)
	}
	if e.Err != nil {
		return fmt.Sprintf("%s reference image: %v", strings.TrimSpace(e.Phase), e.Err)
	}
	return "reference image download failed"
}

func (e *AsyncImageReferenceDownloadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func ParseAsyncImageRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	when, err := http.ParseTime(value)
	if err != nil || !when.After(now) {
		return 0
	}
	return when.Sub(now)
}

// IsAsyncImageReferenceFetchFailureMessage identifies provider responses that
// specifically say an input reference could not be fetched, excluding permanent
// input errors and generated-result downloads. This is not proof that generation
// never started: callers must preserve execution-unknown and retry-budget guards.
func IsAsyncImageReferenceFetchFailureMessage(message string) bool {
	lower := strings.ToLower(strings.Join(strings.Fields(message), " "))
	for _, fragment := range []string{
		"generated image", "generated result", "result image", "output image", "image output",
		"execution_unknown", "execution unknown", "outcome is unknown",
		"may already have been charged", "may already be charged", "already been charged",
		"generation may have started", "generation already started", "execution may have started",
		"do not automatically regenerate", "do not regenerate", "do not retry",
		"content policy", "content policies", "safety policy", "guardrails",
		"content filter", "safety filter", "safety rejected", "content rejected",
		"prompt or input images could not be processed",
		"内容审核", "安全审核", "禁止自动再生成", "不要自动再生成",
		"image_too_many_pixels", "too many pixels", "pixel limit", "pixels exceed",
		"exceeds the configured", "exceed the configured", "image exceeds limit",
		"size limit exceeded", "byte limit exceeded", "mb limit exceeded", "mib limit exceeded",
		"image is too large", "image too large", "payload too large",
		"corrupt image", "corrupted image", "image is corrupt",
		"image_mime_mismatch", "image_signature_mismatch", "declared image type does not match",
		"invalid base64", "invalid image data uri", "unsupported image format",
		"unsupported image type", "url must be an absolute", "blocked network address",
		"blocked addresses", "redirect limit exceeded", "redirects must use https",
	} {
		if strings.Contains(lower, fragment) {
			return false
		}
	}
	// Providers wrap download status codes in plain text or small JSON details.
	// Match status labels rather than bare numbers that may occur in a URL.
	statusText := strings.NewReplacer(
		":", " ", "=", " ", "\"", "", "'", "", "_", " ",
		"{", " ", "}", " ", "[", " ", "]", " ", "(", " ", ")", " ",
		",", " ", ";", " ", ".", " ",
	).Replace(lower)
	statusText = strings.Join(strings.Fields(statusText), " ")
	for _, code := range []string{"401", "403", "404"} {
		for _, label := range []string{"http ", "http status ", "status ", "status code "} {
			if strings.Contains(statusText+" ", label+code+" ") {
				return false
			}
		}
	}
	for _, fragment := range []string{"401 unauthorized", "403 forbidden", "404 not found"} {
		if strings.Contains(statusText, fragment) {
			return false
		}
	}
	if isAsyncImageReferenceAdditionalDownloadFailure(message) {
		return true
	}
	if isAsyncImageReferenceNetworkDownloadFailure(message) {
		return true
	}
	for _, fragment := range []string{
		"image_url fetch failed", "image url fetch failed", "fileuri fetch failed",
		"fileuri download failed", "failed to fetch image", "failed to download image",
		"download reference image", "download openai reference image", "fetch reference image",
		"reference image download failed", "reference image download exceeded its total time budget",
		"reference image fetch failed", "could not fetch image", "unable to fetch image",
	} {
		if strings.Contains(lower, fragment) {
			return true
		}
	}
	// Keep the existing provider-fetch fallback for malformed containers. A bare
	// invalid-image response has no reference-fetch evidence and remains terminal.
	return (strings.Contains(lower, "image container is invalid") &&
		(strings.Contains(lower, "download") || strings.Contains(lower, "fetch") || strings.Contains(lower, "image_url"))) ||
		(strings.Contains(lower, "invalid image") && strings.Contains(lower, "fetch"))
}

func (r *AsyncImageReference) DataURI() string {
	if r == nil {
		return ""
	}
	return "data:" + r.MIMEType + ";base64," + base64.StdEncoding.EncodeToString(r.Data)
}

type AsyncImageReferenceDownloader struct {
	MaxBytes           int64
	MaxPixels          int64
	Timeout            time.Duration
	MaxRedirects       int
	AllowGeneratedHTTP bool
	Resolver           *net.Resolver
	Budget             *AsyncImageReferenceBudget
	BoundLoader        AsyncImageBoundReferenceLoader
	FetchGate          *AsyncImageFetchGate
	Cache              *AsyncImageReferenceCache
}

// AsyncImageFetchGate limits only local reference downloads; it never holds a
// gateway image slot while waiting on a CDN.
type AsyncImageFetchGate struct{ slots chan struct{} }

func NewAsyncImageFetchGate(limit int) *AsyncImageFetchGate {
	if limit <= 0 {
		return nil
	}
	return &AsyncImageFetchGate{slots: make(chan struct{}, limit)}
}
func (g *AsyncImageFetchGate) acquire(ctx context.Context) (func(), error) {
	if g == nil || g.slots == nil {
		return func() {}, nil
	}
	select {
	case g.slots <- struct{}{}:
		return func() { <-g.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type asyncImageReferenceCacheEntry struct {
	reference *AsyncImageReference
	expires   time.Time
	size      int64
}
type AsyncImageReferenceCache struct {
	mu       sync.Mutex
	ttl      time.Duration
	maxBytes int64
	bytes    int64
	entries  map[string]asyncImageReferenceCacheEntry
	inflight map[string]chan struct{}
}

func NewAsyncImageReferenceCache(ttl time.Duration, maxBytes int64) *AsyncImageReferenceCache {
	if ttl <= 0 || maxBytes <= 0 {
		return nil
	}
	return &AsyncImageReferenceCache{ttl: ttl, maxBytes: maxBytes, entries: make(map[string]asyncImageReferenceCacheEntry)}
}
func (c *AsyncImageReferenceCache) get(key string, now time.Time) *AsyncImageReference {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return nil
	}
	if !e.expires.After(now) {
		delete(c.entries, key)
		c.bytes -= e.size
		return nil
	}
	copyRef := *e.reference
	copyRef.Data = append([]byte(nil), e.reference.Data...)
	return &copyRef
}
func (c *AsyncImageReferenceCache) put(key string, ref *AsyncImageReference, now time.Time) {
	if c == nil || ref == nil || int64(len(ref.Data)) > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.entries[key]; ok {
		c.bytes -= old.size
	}
	for c.bytes+int64(len(ref.Data)) > c.maxBytes && len(c.entries) > 0 {
		for k, old := range c.entries {
			delete(c.entries, k)
			c.bytes -= old.size
			break
		}
	}
	copyRef := *ref
	copyRef.Data = append([]byte(nil), ref.Data...)
	size := int64(len(copyRef.Data))
	c.entries[key] = asyncImageReferenceCacheEntry{reference: &copyRef, expires: now.Add(c.ttl), size: size}
	c.bytes += size
}

type AsyncImageBoundReferenceLoader func(ctx context.Context, rawURL string) (reference *AsyncImageReference, handled bool, err error)

type AsyncImageReferenceBudget struct {
	MaxImages      int
	MaxTotalBytes  int64
	MaxTotalPixels int64
	images         int
	totalBytes     int64
	totalPixels    int64
}

func (b *AsyncImageReferenceBudget) consume(reference *AsyncImageReference) error {
	if b == nil || reference == nil {
		return nil
	}
	nextImages := b.images + 1
	nextBytes := b.totalBytes + int64(len(reference.Data))
	nextPixels := b.totalPixels + int64(reference.Width)*int64(reference.Height)
	if b.MaxImages > 0 && nextImages > b.MaxImages {
		return errors.New("reference image count exceeds the configured limit")
	}
	if b.MaxTotalBytes > 0 && nextBytes > b.MaxTotalBytes {
		return errors.New("reference image bytes exceed the configured aggregate limit")
	}
	if b.MaxTotalPixels > 0 && nextPixels > b.MaxTotalPixels {
		return errors.New("reference image pixels exceed the configured aggregate limit")
	}
	b.images, b.totalBytes, b.totalPixels = nextImages, nextBytes, nextPixels
	return nil
}

// consumeURL counts a remote reference that is passed through without local
// download. Byte/pixel budgets are enforced by the upstream fetcher instead.
func (b *AsyncImageReferenceBudget) consumeURL() error {
	if b == nil {
		return nil
	}
	nextImages := b.images + 1
	if b.MaxImages > 0 && nextImages > b.MaxImages {
		return errors.New("reference image count exceeds the configured limit")
	}
	b.images = nextImages
	return nil
}

// ValidateBytes applies the same MIME, decoder, pixel, and byte limits used
// for remote reference images to bytes received from multipart uploads.
func (d AsyncImageReferenceDownloader) ValidateBytes(data []byte, declaredType string) (*AsyncImageReference, error) {
	if int64(len(data)) > d.maxBytes() {
		return nil, errors.New("reference image exceeds the configured size limit")
	}
	return d.validateImage(data, declaredType)
}

// ValidateRemoteURL checks that a reference URL is absolute HTTPS and resolves
// to a public host. It does not download or decode the image body; Gemini
// fetches HTTPS references itself via fileData.fileUri.
func (d AsyncImageReferenceDownloader) ValidateRemoteURL(ctx context.Context, rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	parsed, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Hostname() == "" {
		return errors.New("reference image URL must be an absolute HTTPS URL or an image data URI")
	}
	return validateAsyncImagePublicHost(ctx, d.resolver(), parsed.Hostname())
}

// ValidateGeneratedRemoteURL always accepts HTTPS and optionally accepts HTTP
// for providers that expose completed results over HTTP. Both schemes retain
// the public-host SSRF check.
func (d AsyncImageReferenceDownloader) ValidateGeneratedRemoteURL(ctx context.Context, rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Hostname() == "" ||
		(!strings.EqualFold(parsed.Scheme, "https") &&
			(!d.AllowGeneratedHTTP || !strings.EqualFold(parsed.Scheme, "http"))) {
		message := "generated image URL must be an absolute HTTPS URL or an image data URI"
		if d.AllowGeneratedHTTP {
			message = "generated image URL must be an absolute HTTP or HTTPS URL or an image data URI"
		}
		return errors.New(message)
	}
	return validateAsyncImagePublicHost(ctx, d.resolver(), parsed.Hostname())
}

func (d AsyncImageReferenceDownloader) AcceptRemoteURL(ctx context.Context, rawURL string) error {
	if err := d.ValidateRemoteURL(ctx, rawURL); err != nil {
		return err
	}
	return d.Budget.consumeURL()
}

// ValidatePassthroughURL validates only the URL shape. The provider performs
// the actual fetch for passthrough transport, so local DNS/SSRF resolution is
// intentionally skipped in this mode.
func (d AsyncImageReferenceDownloader) ValidatePassthroughURL(rawURL string) error {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Hostname() == "" {
		return errors.New("reference image URL must be an absolute HTTPS URL or an image data URI")
	}
	if ip, parseErr := netip.ParseAddr(strings.Trim(parsed.Hostname(), "[]")); parseErr == nil && !isAsyncImagePublicIP(ip) {
		return errors.New("reference image URL points to a blocked network address")
	}
	return d.Budget.consumeURL()
}

func (d AsyncImageReferenceDownloader) Download(ctx context.Context, rawURL string) (*AsyncImageReference, error) {
	return d.download(ctx, rawURL, false)
}

// DownloadGenerated reuses reference-download transport protections, but uses
// the fully decoded format as the MIME of an upstream-generated image. Input
// caches, ownership loaders and reference budgets must never affect outputs.
func (d AsyncImageReferenceDownloader) DownloadGenerated(ctx context.Context, rawURL string) (*AsyncImageReference, error) {
	d.BoundLoader = nil
	d.Budget = nil
	d.Cache = nil
	ref, err := d.download(ctx, rawURL, true)
	if err != nil {
		return nil, &generatedImageDownloadError{cause: err}
	}
	return ref, nil
}

// Keep signed URLs out of persisted errors while retaining the original
// cause for cancellation and transport-error classification.
type generatedImageDownloadError struct{ cause error }

func (e *generatedImageDownloadError) Error() string {
	var downloadErr *AsyncImageReferenceDownloadError
	if errors.As(e.cause, &downloadErr) {
		if downloadErr.Phase == "validate" {
			return fmt.Sprintf("invalid generated image: %v", downloadErr.Err)
		}
		if downloadErr.StatusCode > 0 {
			return fmt.Sprintf("download generated image: HTTP status %d", downloadErr.StatusCode)
		}
		return "download generated image: " + downloadErr.Phase + " failed"
	}
	return "invalid generated image: invalid image data URI"
}

func (e *generatedImageDownloadError) Unwrap() error { return e.cause }

func (d AsyncImageReferenceDownloader) download(ctx context.Context, rawURL string, generated bool) (*AsyncImageReference, error) {
	rawURL = strings.TrimSpace(rawURL)
	if d.BoundLoader != nil {
		reference, handled, err := d.BoundLoader(ctx, rawURL)
		if err != nil {
			return nil, &AsyncImageReferenceDownloadError{Phase: "load bound", Err: err}
		}
		if handled {
			return d.accept(reference)
		}
	}
	if strings.HasPrefix(strings.ToLower(rawURL), "data:") {
		reference, err := d.decodeDataURIWithMIME(rawURL, generated)
		if err != nil {
			return nil, err
		}
		return d.accept(reference)
	}
	if generated {
		if err := d.ValidateGeneratedRemoteURL(ctx, rawURL); err != nil {
			return nil, &AsyncImageReferenceDownloadError{Phase: "validate", Err: err}
		}
	} else if err := d.ValidateRemoteURL(ctx, rawURL); err != nil {
		return nil, &AsyncImageReferenceDownloadError{Phase: "validate", Err: err}
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, &AsyncImageReferenceDownloadError{Phase: "validate", Err: errors.New("reference image URL must be an absolute HTTPS URL or an image data URI")}
	}
	if generated && parsed.User != nil {
		return nil, &AsyncImageReferenceDownloadError{Phase: "validate", Err: errors.New("generated image URL must not contain credentials")}
	}
	if cached := d.Cache.get(parsed.String(), time.Now()); cached != nil {
		return d.accept(cached)
	}
	finish, err := d.Cache.acquireURL(ctx, parsed.String())
	if err != nil {
		return nil, &AsyncImageReferenceDownloadError{Phase: "download", Err: err}
	}
	defer finish()
	release, err := d.FetchGate.acquire(ctx)
	if err != nil {
		return nil, &AsyncImageReferenceDownloadError{Phase: "download", Err: err}
	}
	defer release()
	// Another request may have filled the cache while this request waited for
	// the download gate. Re-check before opening a second connection to the
	// same CDN URL.
	if cached := d.Cache.get(parsed.String(), time.Now()); cached != nil {
		return d.accept(cached)
	}

	baseTransport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, &AsyncImageReferenceDownloadError{Phase: "setup", Err: errors.New("reference image downloader requires an HTTP transport")}
	}
	transport := baseTransport.Clone()
	defer transport.CloseIdleConnections()
	transport.Proxy = nil
	transport.DialContext = d.safeDialContext
	client := &http.Client{
		Transport:     transport,
		Timeout:       d.timeout(),
		CheckRedirect: d.checkRedirect,
	}
	if generated {
		client.CheckRedirect = d.checkGeneratedRedirect
	}
	return d.fetchRemoteImage(ctx, parsed, client, generated)
}

func (d AsyncImageReferenceDownloader) checkGeneratedRedirect(req *http.Request, via []*http.Request) error {
	if req.URL != nil && req.URL.User != nil {
		return errors.New("generated image redirect must not contain credentials")
	}
	if len(via) >= d.maxRedirects() {
		return errors.New("reference image redirect limit exceeded")
	}
	if req.URL == nil || (!strings.EqualFold(req.URL.Scheme, "https") &&
		(!d.AllowGeneratedHTTP || !strings.EqualFold(req.URL.Scheme, "http"))) {
		message := "generated image redirects must use HTTPS"
		if d.AllowGeneratedHTTP {
			message = "generated image redirects must use HTTP or HTTPS when generated HTTP is enabled"
		}
		return errors.New(message)
	}
	if len(via) > 0 && via[len(via)-1].URL != nil &&
		strings.EqualFold(via[len(via)-1].URL.Scheme, "https") &&
		strings.EqualFold(req.URL.Scheme, "http") {
		return errors.New("generated image redirect cannot downgrade from HTTPS to HTTP")
	}
	return validateAsyncImagePublicHost(req.Context(), d.resolver(), req.URL.Hostname())
}

func (d AsyncImageReferenceDownloader) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= d.maxRedirects() {
		return errors.New("reference image redirect limit exceeded")
	}
	if req.URL == nil || !strings.EqualFold(req.URL.Scheme, "https") {
		return errors.New("reference image redirects must use HTTPS")
	}
	return validateAsyncImagePublicHost(req.Context(), d.resolver(), req.URL.Hostname())
}

func (d AsyncImageReferenceDownloader) fetchRemoteImage(ctx context.Context, parsed *url.URL, client *http.Client, generated bool) (*AsyncImageReference, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, &AsyncImageReferenceDownloadError{Phase: "request", Err: err}
	}
	req.Header.Set("Accept", "image/webp,image/png,image/jpeg")
	resp, err := client.Do(req)
	if err != nil {
		return nil, &AsyncImageReferenceDownloadError{Phase: "download", Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, &AsyncImageReferenceDownloadError{
			Phase: "response", StatusCode: resp.StatusCode,
			RetryAfter: ParseAsyncImageRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		}
	}
	if resp.ContentLength > d.maxBytes() {
		return nil, &AsyncImageReferenceDownloadError{Phase: "validate", Err: errors.New("reference image exceeds the configured size limit")}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, d.maxBytes()+1))
	if err != nil {
		return nil, &AsyncImageReferenceDownloadError{Phase: "read", Err: err}
	}
	if int64(len(data)) > d.maxBytes() {
		return nil, &AsyncImageReferenceDownloadError{Phase: "validate", Err: errors.New("reference image exceeds the configured size limit")}
	}
	var reference *AsyncImageReference
	if generated {
		reference, err = d.ValidateGeneratedBytes(data)
	} else {
		reference, err = d.validateDownloadedImage(data, resp.Header.Get("Content-Type"))
	}
	if err != nil {
		return nil, &AsyncImageReferenceDownloadError{Phase: "validate", Err: err}
	}
	d.Cache.put(parsed.String(), reference, time.Now())
	return d.accept(reference)
}

func (d AsyncImageReferenceDownloader) accept(reference *AsyncImageReference) (*AsyncImageReference, error) {
	if reference == nil {
		return nil, errors.New("reference image is unavailable")
	}
	if err := d.Budget.consume(reference); err != nil {
		return nil, err
	}
	return reference, nil
}

func (d AsyncImageReferenceDownloader) decodeDataURI(raw string) (*AsyncImageReference, error) {
	return d.decodeDataURIWithMIME(raw, false)
}

func (d AsyncImageReferenceDownloader) decodeDataURIWithMIME(raw string, generated bool) (*AsyncImageReference, error) {
	comma := strings.IndexByte(raw, ',')
	if comma <= len("data:") {
		return nil, errors.New("invalid image data URI")
	}
	meta := raw[len("data:"):comma]
	if !strings.HasSuffix(strings.ToLower(meta), ";base64") {
		return nil, errors.New("image data URI must use base64 encoding")
	}
	contentType := strings.TrimSpace(meta[:len(meta)-len(";base64")])
	if generated {
		// Bound actual decoded bytes rather than the padded Base64 estimate;
		// a valid image exactly at the byte limit must still be accepted.
		decoder := base64.NewDecoder(base64.StdEncoding.Strict(), strings.NewReader(raw[comma+1:]))
		data, err := io.ReadAll(io.LimitReader(decoder, d.maxBytes()+1))
		if err != nil {
			return nil, errors.New("invalid base64 image data URI")
		}
		return d.ValidateGeneratedBytes(data)
	}
	decodedLen := base64.StdEncoding.DecodedLen(len(raw) - comma - 1)
	if int64(decodedLen) > d.maxBytes() {
		return nil, errors.New("reference image exceeds the configured size limit")
	}
	data, err := base64.StdEncoding.Strict().DecodeString(raw[comma+1:])
	if err != nil {
		return nil, errors.New("invalid base64 image data URI")
	}
	return d.validateImage(data, contentType)
}

func (d AsyncImageReferenceDownloader) validateImage(data []byte, declaredType string) (*AsyncImageReference, error) {
	validated, err := ValidateImageBytes(data, declaredType, d.maxBytes(), d.maxPixels())
	if err != nil {
		return nil, err
	}
	return &AsyncImageReference{
		MIMEType: validated.MIMEType,
		Data:     validated.Data,
		Width:    validated.Width,
		Height:   validated.Height,
		SHA256:   validated.SHA256,
	}, nil
}

func (d AsyncImageReferenceDownloader) validateDownloadedImage(data []byte, declaredType string) (*AsyncImageReference, error) {
	ref, err := d.validateImage(data, declaredType)
	if err == nil {
		return ref, nil
	}
	if normalized := normalizeAsyncImageTrailingData(data, declaredType, err); normalized != nil {
		return d.validateImage(normalized, declaredType)
	}
	return nil, err
}

// normalizeAsyncImageTrailingData removes only bytes that are provably after
// a complete PNG/JPEG/WebP container. It is intentionally limited to the
// downloader path; the general image-library validator remains strict.
func normalizeAsyncImageTrailingData(data []byte, declaredType string, cause error) []byte {
	if cause == nil || !strings.Contains(strings.ToLower(cause.Error()), "trailing") && !strings.Contains(strings.ToLower(cause.Error()), "terminator") && !strings.Contains(strings.ToLower(cause.Error()), "container length") {
		return nil
	}
	format := ""
	if len(data) >= 8 && bytes.Equal(data[:8], []byte("\x89PNG\r\n\x1a\n")) {
		format = "png"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		format = "webp"
	}
	if len(data) >= 2 && data[0] == 0xff && data[1] == 0xd8 {
		format = "jpeg"
	}
	if format == "png" {
		pos := 8
		for pos+12 <= len(data) {
			length := int64(binary.BigEndian.Uint32(data[pos : pos+4]))
			if length < 0 || int64(pos)+12+length > int64(len(data)) {
				return nil
			}
			kind := string(data[pos+4 : pos+8])
			pos += int(12 + length)
			if kind == "IEND" {
				return append([]byte(nil), data[:pos]...)
			}
		}
	}
	if format == "webp" && len(data) >= 12 {
		declared := int(binary.LittleEndian.Uint32(data[4:8])) + 8
		if declared >= 12 && declared <= len(data) {
			return append([]byte(nil), data[:declared]...)
		}
	}
	if format == "jpeg" {
		for i := 2; i+1 < len(data); i++ {
			if data[i] == 0xff && data[i+1] == 0xd9 {
				return append([]byte(nil), data[:i+2]...)
			}
		}
	}
	return nil
}

func imageFormatMIME(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "jpg", "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "gif":
		return "image/gif"
	case "svg":
		return "image/svg+xml"
	case "webp":
		return "image/webp"
	default:
		return "application/octet-stream"
	}
}

func (d AsyncImageReferenceDownloader) safeDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := d.resolver().LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("reference image host could not be resolved: %w", err)
	}
	if len(addresses) == 0 {
		return nil, errors.New("reference image host could not be resolved")
	}
	var lastErr error
	for _, ip := range addresses {
		if !isAsyncImagePublicIP(ip) {
			continue
		}
		dialer := net.Dialer{Timeout: d.timeout()}
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("reference image host resolves only to blocked addresses")
}

func validateAsyncImagePublicHost(ctx context.Context, resolver *net.Resolver, host string) error {
	host = strings.TrimSpace(host)
	if host == "" {
		return errors.New("reference image URL host is required")
	}
	if parsed, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		if !isAsyncImagePublicIP(parsed) {
			return errors.New("reference image URL points to a blocked network address")
		}
		return nil
	}
	addresses, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return fmt.Errorf("reference image host could not be resolved: %w", err)
	}
	if len(addresses) == 0 {
		return errors.New("reference image host could not be resolved")
	}
	for _, ip := range addresses {
		if !isAsyncImagePublicIP(ip) {
			return errors.New("reference image host resolves to a blocked network address")
		}
	}
	return nil
}

var asyncImageBlockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2002::/16"),
}

func isAsyncImagePublicIP(ip netip.Addr) bool {
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	if ip.Is4In6() {
		ip = ip.Unmap()
	}
	for _, prefix := range asyncImageBlockedPrefixes {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

func (d AsyncImageReferenceDownloader) resolver() *net.Resolver {
	if d.Resolver != nil {
		return d.Resolver
	}
	return net.DefaultResolver
}

func (d AsyncImageReferenceDownloader) maxBytes() int64 {
	if d.MaxBytes > 0 {
		return d.MaxBytes
	}
	return defaultAsyncImageReferenceMaxBytes
}

func (d AsyncImageReferenceDownloader) maxPixels() int64 {
	if d.MaxPixels > 0 {
		return d.MaxPixels
	}
	return defaultAsyncImageReferenceMaxPixels
}

func (d AsyncImageReferenceDownloader) timeout() time.Duration {
	if d.Timeout > 0 {
		return d.Timeout
	}
	return defaultAsyncImageReferenceTimeout
}

func (d AsyncImageReferenceDownloader) maxRedirects() int {
	if d.MaxRedirects > 0 {
		return d.MaxRedirects
	}
	return defaultAsyncImageReferenceMaxRedirects
}

// BuildGeminiAsyncChatBody produces a Chat Completions request for Gemini async
// image generation. HTTPS reference URLs are passed through for upstream
// fileData.fileUri fetching; data URIs are validated locally and kept as
// inline-compatible image_url values. Compatibility code maps HTTPS URLs to
// Gemini fileData and data URIs to inlineData.
func BuildGeminiAsyncChatBody(ctx context.Context, req *AsyncImageNormalizedRequest, downloader AsyncImageReferenceDownloader) ([]byte, error) {
	return BuildGeminiAsyncChatBodyWithTransport(ctx, req, downloader, AsyncImageReferenceTransportPassthrough)
}

func BuildGeminiAsyncChatBodyWithTransport(ctx context.Context, req *AsyncImageNormalizedRequest, downloader AsyncImageReferenceDownloader, transportMode string) ([]byte, error) {
	if req == nil {
		return nil, errors.New("normalized image request is required")
	}
	content := make([]any, 0, len(req.Parts))
	for _, part := range req.Parts {
		switch part.Type {
		case "text":
			content = append(content, map[string]any{"type": "text", "text": part.Text})
		case "image_url":
			rawURL := strings.TrimSpace(part.URL)
			if rawURL == "" {
				return nil, errors.New("invalid reference image: empty url")
			}
			local := strings.EqualFold(strings.TrimSpace(transportMode), AsyncImageReferenceTransportLocal)
			if strings.HasPrefix(strings.ToLower(rawURL), "data:") || local {
				imageRef, err := downloader.Download(ctx, rawURL)
				if err != nil {
					return nil, fmt.Errorf("invalid reference image: %w", err)
				}
				rawURL = imageRef.DataURI()
			} else {
				if err := downloader.ValidatePassthroughURL(rawURL); err != nil {
					return nil, fmt.Errorf("invalid reference image: %w", err)
				}
			}
			content = append(content, map[string]any{
				"type":      "image_url",
				"image_url": map[string]any{"url": rawURL},
			})
		default:
			return nil, fmt.Errorf("unsupported normalized content part %q", part.Type)
		}
	}
	imageConfig := map[string]any{}
	if req.ImageSize != "" {
		imageConfig["image_size"] = req.ImageSize
	}
	if req.AspectRatio != "" {
		imageConfig["aspect_ratio"] = req.AspectRatio
	}
	out := map[string]any{
		"model":  req.Model,
		"stream": false,
		"messages": []any{map[string]any{
			"role":    "user",
			"content": content,
		}},
		"extra_body": map[string]any{
			"google": map[string]any{"image_config": imageConfig},
		},
	}
	return json.Marshal(out)
}

func AsyncImageTaskRequestHash(platform, dialect, sourcePath string, body []byte) string {
	h := sha256.New()
	_, _ = io.WriteString(h, strings.TrimSpace(platform))
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, strings.TrimSpace(dialect))
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, strings.TrimSpace(sourcePath))
	_, _ = io.WriteString(h, "\x00")
	_, _ = h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// AsyncImageSignedURLExpiryUnix returns zero for a public URL and an absolute
// expiry for signed URLs. Keeping this helper here makes the SC response's
// expires_at semantics explicit and testable.
func AsyncImageSignedURLExpiryUnix(now time.Time, expiry time.Duration, public bool) int64 {
	if public || expiry <= 0 {
		return 0
	}
	return now.Add(expiry).Unix()
}

package helps

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// DecodeResponseBody decodes declared encodings in reverse order, or sniffs gzip/zstd without a header.
// Closing the returned body also closes all decoders and the original body, including on setup errors.
func DecodeResponseBody(body io.ReadCloser, header http.Header) (io.ReadCloser, error) {
	if encoding := strings.Join(header.Values("Content-Encoding"), ","); encoding != "" || body == nil {
		return util.DecodeContentEncoding(body, encoding)
	}
	// Detect missing labels on the first Read. An SSE upstream may send headers
	// long before its first byte, so peeking here would block the caller.
	return &sniffedResponseBody{body: body, reader: bufio.NewReader(body)}, nil
}

// sniffedResponseBody inspects gzip/zstd magic bytes without consuming them.
// Brotli and deflate have no reliable magic sequence.
type sniffedResponseBody struct {
	body    io.ReadCloser
	reader  *bufio.Reader
	once    sync.Once
	mu      sync.Mutex
	decoder io.ReadCloser
	err     error
}

func (s *sniffedResponseBody) detect() {
	first, _ := s.reader.Peek(1)
	if len(first) == 0 || (first[0] != 0x1f && first[0] != 0x28) {
		return
	}
	magic, errPeek := s.reader.Peek(4)
	if errPeek != nil && !(errPeek == io.EOF && len(magic) >= 2) {
		return
	}
	var encoding string
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		encoding = "gzip"
	case len(magic) == 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd:
		encoding = "zstd"
	default:
		return
	}
	// Close must be able to interrupt a blocked peek or decoder setup.
	decoder, errDecode := util.DecodeContentEncoding(io.NopCloser(s.reader), encoding)
	if errDecode != nil {
		s.err = fmt.Errorf("magic-byte %s: %w", encoding, errDecode)
		return
	}
	s.mu.Lock()
	s.decoder = decoder
	s.mu.Unlock()
}

func (s *sniffedResponseBody) Read(p []byte) (int, error) {
	s.once.Do(s.detect)
	if s.err != nil {
		return 0, s.err
	}
	if s.decoder != nil {
		return s.decoder.Read(p)
	}
	return s.reader.Read(p)
}

func (s *sniffedResponseBody) Close() error {
	s.mu.Lock()
	decoder := s.decoder
	s.mu.Unlock()
	var errDecoder error
	if decoder != nil {
		errDecoder = decoder.Close()
	}
	if errClose := s.body.Close(); errClose != nil {
		return errClose
	}
	return errDecoder
}

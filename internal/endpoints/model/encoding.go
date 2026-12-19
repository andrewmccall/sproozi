package model

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"strings"

	"github.com/klauspost/compress/zstd"
)

var (
	errUnsupportedEncoding = errors.New("unsupported request content encoding")
	errUndecodableBody     = errors.New("request body could not be decoded")
	errDecodedTooLarge     = errors.New("decoded body exceeds the gateway limit")
)

// maxZstdWindow is the largest window a zstd frame may declare; clients use
// windows of a few MiB. It costs no memory, because decodeZstd allocates no
// window.
const maxZstdWindow = 32 << 20

const encodingZstd = "zstd"

// decodeBody decodes a request body with a gzip or zstd Content-Encoding, such
// as Codex sends to the ChatGPT backend, so the gateway inspects and forwards
// plain JSON. The decoded body may have at most limit bytes.
func decodeBody(encoding string, encoded []byte, limit int64) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
		return encoded, nil
	case "gzip":
		reader, err := gzip.NewReader(bytes.NewReader(encoded))
		if err != nil {
			return nil, errUndecodableBody
		}
		defer func() { _ = reader.Close() }()
		return readDecoded(reader, limit)
	case encodingZstd:
		return decodeZstd(encoded, limit)
	}
	return nil, errUnsupportedEncoding
}

// readDecoded reads at most limit decoded bytes, telling a corrupt body apart
// from one that decodes past the limit.
func readDecoded(reader io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, errUndecodableBody
	}
	if int64(len(data)) > limit {
		return nil, errDecodedTooLarge
	}
	return data, nil
}

// decodeZstd decodes into one buffer of limit bytes. A streaming decoder
// instead allocates the window the frame declares, so a body of a few bytes
// could take maxZstdWindow. The buffer's capacity bounds the body because the
// library's own memory limit would also refuse windows larger than it.
func decodeZstd(encoded []byte, limit int64) ([]byte, error) {
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderMaxWindow(maxZstdWindow), zstd.WithDecodeAllCapLimit(true),
		zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
	if err != nil {
		return nil, errUndecodableBody
	}
	defer decoder.Close()
	data, err := decoder.DecodeAll(encoded, make([]byte, 0, limit))
	if errors.Is(err, zstd.ErrDecoderSizeExceeded) {
		return nil, errDecodedTooLarge
	}
	if err != nil {
		return nil, errUndecodableBody
	}
	return data, nil
}

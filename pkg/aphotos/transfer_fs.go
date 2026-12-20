package aphotos

import (
	"errors"
	"fmt"
	"hash"
	"io"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

var copyBufferPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32*1024)
		return &b
	},
}

func pooledCopy(dst io.Writer, src io.Reader) (int64, error) {
	bufp, _ := copyBufferPool.Get().(*[]byte)
	defer copyBufferPool.Put(bufp)
	return io.CopyBuffer(dst, src, *bufp)
}

type hashingProgressReader struct {
	r          io.Reader
	hasher     hash.Hash
	progress   ProgressFunc
	sourcePath string
	name       string
	totalBytes int64
	readBytes  int64
}

func (h *hashingProgressReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	if n > 0 {
		_, _ = h.hasher.Write(p[:n])
		h.readBytes += int64(n)
		if h.progress != nil {
			h.progress(TransferProgress{
				SourcePath:       h.sourcePath,
				Name:             h.name,
				BytesTransferred: h.readBytes,
				TotalBytes:       h.totalBytes,
			})
		}
	}
	return n, err
}

func failedTransferResult(nodeID, name, localPath string, nBytes int64, md5Hex string, err error) *TransferResult {
	msg := ""
	if err != nil {
		msg = Redact(err.Error())
	}
	return &TransferResult{
		Status:       TransferFailed,
		NodeID:       nodeID,
		Name:         name,
		LocalPath:    localPath,
		Bytes:        nBytes,
		MD5:          md5Hex,
		Error:        err,
		ErrorMessage: msg,
	}
}

func normalizeConflictPolicy(p ConflictPolicy) (ConflictPolicy, error) {
	trimmed := ConflictPolicy(strings.ToLower(strings.TrimSpace(string(p))))
	switch trimmed {
	case "", ConflictFail:
		return ConflictFail, nil
	case ConflictSkip:
		return ConflictSkip, nil
	case ConflictRename:
		return ConflictRename, nil
	default:
		return "", &ConfigError{
			Field:   "conflict_policy",
			Message: fmt.Sprintf("unsupported conflict policy %q (must be fail, skip, or rename)", p),
		}
	}
}

func disambiguateFileName(name string, index int) string {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if stem == "" {
		return fmt.Sprintf("%s (%d)", name, index)
	}
	return fmt.Sprintf("%s (%d)%s", stem, index, ext)
}

func openLocalUploadFile(localPath string) (*os.File, os.FileInfo, error) {
	cleaned := strings.TrimSpace(localPath)
	f, err := os.Open(cleaned)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, nil, &ConfigError{
			Field:   "local_path",
			Message: fmt.Sprintf("path %q is a directory", cleaned),
		}
	}
	return f, info, nil
}

func resolveDownloadFileName(explicitName, contentDisposition, nodeID string) string {
	for _, candidate := range []string{
		strings.TrimSpace(explicitName),
		parseDispositionFileName(contentDisposition),
		strings.TrimSpace(nodeID),
	} {
		if safe := sanitizeSingleFileName(candidate); safe != "" {
			return safe
		}
	}
	return "download.bin"
}

func parseDispositionFileName(headerVal string) string {
	h := strings.TrimSpace(headerVal)
	if h == "" {
		return ""
	}
	if _, params, err := mime.ParseMediaType(h); err == nil {
		if fn := strings.TrimSpace(params["filename"]); fn != "" {
			return fn
		}
		if fnStar := strings.TrimSpace(params["filename*"]); fnStar != "" {
			return fnStar
		}
	}
	for part := range strings.SplitSeq(h, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(kv[0]))
		val := strings.Trim(strings.TrimSpace(kv[1]), `"'`)
		if key == "filename*" {
			if idx := strings.Index(val, "''"); idx >= 0 {
				val = val[idx+2:]
			}
			if decoded, err := url.PathUnescape(val); err == nil && strings.TrimSpace(decoded) != "" {
				return decoded
			}
		}
		if key == "filename" && val != "" {
			return val
		}
	}
	return ""
}

func sanitizeSingleFileName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = strings.ReplaceAll(s, `\`, `/`)
	if len(s) >= 2 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) && s[1] == ':' {
		s = s[2:]
	}
	parts := strings.Split(s, "/")
	base := ""
	for _, part := range slices.Backward(parts) {
		p := strings.TrimSpace(part)
		if p != "" && p != "." && p != ".." {
			base = p
			break
		}
	}
	base = filepath.Base(base)
	if base == "" || base == "." || base == ".." || base == "/" || base == `\` {
		return ""
	}
	return base
}

func joinWithinDir(cleanDestDir, safeName string) (string, error) {
	if safeName == "" || safeName == "." || safeName == ".." || strings.ContainsAny(safeName, `/\`) {
		return "", &ConfigError{
			Field:   "file_name",
			Message: fmt.Sprintf("unsafe download file name %q", safeName),
		}
	}
	joined := filepath.Join(cleanDestDir, safeName)
	rel, err := filepath.Rel(cleanDestDir, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.Dir(joined) != cleanDestDir {
		return "", &ConfigError{
			Field:   "file_name",
			Message: fmt.Sprintf("download path %q escapes destination directory", safeName),
		}
	}
	return joined, nil
}

func finalizeDownloadTempFile(tmpPath, cleanDestDir, safeName string, policy ConflictPolicy) (resolvedName, resolvedPath string, skipped bool, err error) {
	maxAttempts := 1
	if policy == ConflictRename {
		maxAttempts = 10000
	}
	for attempt := range maxAttempts {
		candName := safeName
		if attempt > 0 {
			candName = disambiguateFileName(safeName, attempt)
		}
		candPath, err := joinWithinDir(cleanDestDir, candName)
		if err != nil {
			return safeName, "", false, err
		}
		err = atomicClaimAndMoveFile(tmpPath, candPath)
		if err == nil {
			return candName, candPath, false, nil
		}
		if errors.Is(err, os.ErrExist) {
			switch policy {
			case ConflictSkip:
				_ = os.Remove(tmpPath)
				return candName, candPath, true, nil
			case ConflictRename:
				continue
			default:
				return candName, candPath, false, &ConflictError{
					Endpoint: "/nodes/contentRedirection",
					Message:  fmt.Sprintf("local file %q already exists at %s", candName, candPath),
				}
			}
		}
		return candName, candPath, false, err
	}
	return safeName, "", false, &ConflictError{
		Endpoint: "/nodes/contentRedirection",
		Message:  fmt.Sprintf("exhausted conflict rename attempts for %q", safeName),
	}
}

func atomicClaimAndMoveFile(tmpPath, destPath string) error {
	if err := os.Link(tmpPath, destPath); err == nil {
		_ = os.Remove(tmpPath)
		return nil
	} else if errors.Is(err, os.ErrExist) {
		return os.ErrExist
	}

	dst, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return os.ErrExist
		}
		return err
	}
	src, err := os.Open(tmpPath)
	if err != nil {
		_ = dst.Close()
		_ = os.Remove(destPath)
		return err
	}
	_, copyErr := pooledCopy(dst, src)
	_ = src.Close()
	closeErr := dst.Close()
	if copyErr != nil {
		_ = os.Remove(destPath)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(destPath)
		return closeErr
	}
	_ = os.Remove(tmpPath)
	return nil
}

func detectUploadContentType(explicit, fileName string) string {
	ct := strings.TrimSpace(explicit)
	if ct != "" {
		return ct
	}
	if ext := filepath.Ext(fileName); ext != "" {
		if guessed := mime.TypeByExtension(ext); guessed != "" {
			return guessed
		}
	}
	return "application/octet-stream"
}

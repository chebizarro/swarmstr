package skills

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

type LibraryUploadRequest struct {
	Action   string `json:"action"`
	Slug     string `json:"slug"`
	UploadID string `json:"uploadId"`
	Size     int    `json:"sizeBytes"`
	Offset   int    `json:"offset"`
	SHA256   string `json:"sha256"`
	Data     string `json:"data"`
}
type libraryUpload struct {
	root, profile, slug, digest string
	size                        int
	data                        []byte
	expires                     time.Time
	published                   *LibraryReceipt
}

var libraryUploads = map[string]*libraryUpload{} // guarded by libraryLock

const libraryUploadMaxChunk = 256 << 10

func (l Library) Upload(ctx context.Context, a LibraryActor, r LibraryUploadRequest, policy LibraryPolicy) (any, error) {
	libraryLock.Lock()
	defer libraryLock.Unlock()
	if err := a.check(); err != nil {
		return nil, err
	}
	now := time.Now()
	for id, u := range libraryUploads {
		if !now.Before(u.expires) {
			delete(libraryUploads, id)
		}
	}
	offset := func(id string, n int) map[string]any {
		return map[string]any{"uploadId": id, "offset": n, "maxChunkBytes": libraryUploadMaxChunk}
	}
	if r.Action == "begin" {
		if len(libraryUploads) >= 8 {
			return nil, fmt.Errorf("skill library upload capacity reached")
		}
		if r.Size < 1 || r.Size > libraryMaxBundle || !libraryDigest.MatchString(r.SHA256) {
			return nil, fmt.Errorf("invalid skill library upload")
		}
		id := uuid.NewString()
		libraryUploads[id] = &libraryUpload{root: l.Root, profile: a.Profile, slug: r.Slug, digest: r.SHA256, size: r.Size, expires: now.Add(10 * time.Minute)}
		return offset(id, 0), nil
	}
	u := libraryUploads[r.UploadID]
	if u == nil || u.root != l.Root || u.profile != a.Profile {
		return nil, fmt.Errorf("skill library upload not found")
	}
	switch r.Action {
	case "chunk":
		if u.published != nil {
			return nil, fmt.Errorf("invalid request: skill upload already published")
		}
		data, err := base64.StdEncoding.Strict().DecodeString(r.Data)
		if err != nil || len(data) == 0 || len(data) > libraryUploadMaxChunk || r.Offset < 0 || r.Offset > u.size || len(data) > u.size-r.Offset {
			return nil, fmt.Errorf("invalid skill library upload chunk")
		}
		end := r.Offset + len(data)
		if r.Offset < len(u.data) && end <= len(u.data) && bytes.Equal(u.data[r.Offset:end], data) {
			return offset(r.UploadID, len(u.data)), nil
		}
		if r.Offset != len(u.data) {
			return nil, fmt.Errorf("invalid request: upload offset conflict")
		}
		u.data = append(u.data, data...)
		return offset(r.UploadID, len(u.data)), nil
	case "commit":
		if u.published != nil {
			copy := *u.published
			copy.State = "unchanged"
			return copy, nil
		}
		if len(u.data) != u.size || fmt.Sprintf("%x", sha256.Sum256(u.data)) != u.digest {
			return nil, fmt.Errorf("invalid bundle: upload size or digest mismatch")
		}
		bundle, err := decodeLibraryArchive(u.data, u.slug)
		if err != nil {
			return nil, err
		}
		receipt, err := l.publish(ctx, a, bundle, InstallRecord{Source: "library-upload", Origin: "profile:" + a.Profile, Revision: u.digest}, policy)
		if err != nil {
			return nil, err
		}
		u.data = nil
		u.published = &receipt
		return receipt, nil
	default:
		return nil, fmt.Errorf("invalid skill library upload action")
	}
}

func decodeLibraryArchive(data []byte, slug string) (LibrarySaveRequest, error) {
	out := LibrarySaveRequest{Slug: slug}
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(reader.File) > 512 {
		return out, fmt.Errorf("invalid skill library ZIP")
	}
	total := 0
	seen := map[string]bool{}
	for _, f := range reader.File {
		if f.Mode().IsDir() {
			continue
		}
		if !f.Mode().IsRegular() || !validLibraryPath(f.Name) || seen[f.Name] || f.UncompressedSize64 > libraryMaxFile {
			return out, fmt.Errorf("invalid skill library ZIP member")
		}
		seen[f.Name] = true
		stream, err := f.Open()
		if err != nil {
			return out, fmt.Errorf("invalid skill library ZIP member")
		}
		b, err := io.ReadAll(io.LimitReader(stream, libraryMaxFile+1))
		_ = stream.Close()
		total += len(b)
		if err != nil || len(b) > libraryMaxFile || total > libraryMaxBundle {
			return out, fmt.Errorf("invalid skill library ZIP size")
		}
		if f.Name == "SKILL.md" {
			if !utf8.Valid(b) {
				return out, fmt.Errorf("invalid skill UTF-8")
			}
			out.Content = string(b)
			continue
		}
		file := LibraryFile{Path: f.Name, Content: string(b)}
		if !utf8.Valid(b) {
			file.Content = base64.StdEncoding.EncodeToString(b)
			file.Encoding = "base64"
		}
		out.Files = append(out.Files, file)
	}
	if out.Content == "" {
		return out, fmt.Errorf("invalid skill library ZIP: SKILL.md is required")
	}
	return out, nil
}

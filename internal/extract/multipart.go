package extract

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// ErrMultipart denotes a malformed multipart stream or an invalid upload mode.
var ErrMultipart = errors.New("expected multipart/form-data with either one ZIP file field named file or one or more files fields")

// FromMultipart streams individual files into a private staging tree. It reads
// raw Content-Disposition filenames rather than Part.FileName, which strips
// directory components on some platforms. As with ZIP, the caller owns cleanup.
func FromMultipart(ctx context.Context, first *multipart.Part, mr *multipart.Reader, dir string, limits Limits) (Result, int64, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Result{}, 0, err
	}
	defer root.Close()
	parents := map[string]bool{".": true}
	seen := make(map[string]bool)
	descendants := make(map[string]bool)
	var result Result
	var bytesRead int64
	var candidate string
	var firstFile, multiple bool
	for part := first; part != nil; {
		if err := ctx.Err(); err != nil {
			return Result{}, 0, err
		}
		if part.FormName() != "files" {
			return Result{}, 0, ErrMultipart
		}
		_, params, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if err != nil || params["filename"] == "" {
			return Result{}, 0, ErrMultipart
		}
		name := params["filename"]
		if !validName(name) || seen[name] || descendants[name] {
			return Result{}, 0, ErrPath
		}
		seen[name] = true
		for i := 0; i < len(name); i++ {
			if name[i] == '/' {
				parent := name[:i]
				if seen[parent] {
					return Result{}, 0, ErrPath
				}
				descendants[parent] = true
			}
		}
		if strings.HasPrefix(name, ".") || strings.Contains(name, "/.") {
			n, err := io.Copy(io.Discard, checkedReader{ctx, part})
			bytesRead += n
			if err != nil {
				return Result{}, 0, multipartReadError(err)
			}
		} else {
			if result.FileCount >= limits.FileCount {
				return Result{}, 0, ErrCount
			}
			remaining := limits.SizeBytes - result.SizeBytes
			local, err := filepath.Localize(name)
			if err != nil {
				return Result{}, 0, ErrPath
			}
			if err := makeParentDirs(root, filepath.Dir(local), parents); err != nil {
				return Result{}, 0, err
			}
			w, err := root.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return Result{}, 0, fileError(err)
			}
			src := checkedReader{ctx, part}
			n, copyErr := io.Copy(w, io.LimitReader(src, remaining))
			bytesRead += n
			if copyErr == nil && n == remaining {
				var extra [1]byte
				if k, readErr := src.Read(extra[:]); k != 0 {
					bytesRead += int64(k)
					copyErr = ErrSize
				} else if readErr != io.EOF {
					copyErr = readErr
				}
			}
			closeErr := w.Close()
			if copyErr != nil {
				if errors.Is(copyErr, ErrSize) {
					return Result{}, 0, ErrSize
				}
				return Result{}, 0, multipartReadError(copyErr)
			}
			if closeErr != nil {
				return Result{}, 0, closeErr
			}
			result.SizeBytes += n
			result.FileCount++
			top, _, nested := strings.Cut(name, "/")
			if !firstFile {
				firstFile = true
				if nested {
					candidate = top
				}
			} else if top != candidate {
				multiple = true
			}
		}
		part, err = mr.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Result{}, 0, multipartReadError(err)
		}
	}
	if !firstFile {
		return Result{}, 0, ErrEmpty
	}
	result.Dir = dir
	if candidate != "" && !multiple {
		result.Dir = filepath.Join(dir, candidate)
	}
	return result, bytesRead, nil
}

func multipartReadError(err error) error {
	var max *http.MaxBytesError
	var path *fs.PathError
	if errors.As(err, &max) || errors.As(err, &path) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrShortWrite) {
		return err
	}
	return ErrMultipart
}

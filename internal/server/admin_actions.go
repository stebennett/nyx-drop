package server

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"nyx-drop/internal/reaper"
	"nyx-drop/internal/slug"
	"nyx-drop/internal/store"
	"nyx-drop/internal/update"
)

func (a *adminAuth) siteAction(d Deps, sites *siteRoutes, action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !slug.Valid(id) {
			writeAdminError(w, http.StatusNotFound, "site not found")
			return
		}
		unlock := sites.locks.Lock(id)
		if err := sites.updates.Settle(r.Context(), id); err != nil {
			unlock()
			a.log.Error("settle site before admin action", "site", id, "error", err)
			writeAdminError(w, http.StatusInternalServerError, "internal error")
			return
		}
		row, err := d.Store.Get(r.Context(), id)
		if err != nil {
			unlock()
			a.siteActionError(w, id, err)
			return
		}
		switch action {
		case "permanent":
			if !row.Permanent {
				err = d.Store.SetPermanent(r.Context(), id, true, time.Time{})
				if err == nil {
					a.log.Info("made permanent", "site", id)
				}
			}
			unlock()
			if err != nil {
				a.siteActionError(w, id, err)
				return
			}
			a.refreshCounts(r.Context(), d, id)
			writeJSON(w, http.StatusOK, struct {
				ID        string `json:"id"`
				Permanent bool   `json:"permanent"`
			}{id, true})
		case "temporary":
			// A transition gets a fresh TTL. Repeating DELETE is a no-op.
			expiry := row.ExpiresAt
			if row.Permanent {
				expiry = a.clock.Now().UTC().Add(d.Config.TTL)
				err = d.Store.SetPermanent(r.Context(), id, false, expiry)
				if err == nil {
					a.log.Info("permanence unset", "site", id, "expires_at", expiry)
				}
			}
			unlock()
			if err != nil {
				a.siteActionError(w, id, err)
				return
			}
			a.refreshCounts(r.Context(), d, id)
			writeJSON(w, http.StatusOK, struct {
				ID        string    `json:"id"`
				Permanent bool      `json:"permanent"`
				ExpiresAt time.Time `json:"expires_at"`
			}{id, false, expiry})
		case "delete":
			// SQLite is authoritative: remove the row first so all new lookups fail.
			err = d.Store.Delete(r.Context(), id)
			if err != nil {
				unlock()
				a.siteActionError(w, id, err)
				return
			}
			d.Metrics.SitesDeleted.Inc()
			a.log.Info("site deleted", "site", id)
			err = reaper.SafeRemoveTree(filepath.Join(sites.sitesDir, id))
			unlock()
			a.refreshCounts(r.Context(), d, id)
			if err != nil {
				a.log.Error("remove deleted site tree", "site", id, "error", err)
				writeAdminError(w, http.StatusInternalServerError, "internal error")
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "download":
			file, err := snapshotSite(sites, row)
			unlock()
			if err != nil {
				a.log.Error("snapshot site download", "site", id, "error", err)
				writeAdminError(w, http.StatusInternalServerError, "internal error")
				return
			}
			defer func() {
				file.Close()
				if err := os.Remove(file.Name()); err != nil {
					a.log.Error("clean download snapshot", "site", id, "error", err)
				}
			}()
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", id+".zip"))
			// The complete private snapshot is independent of later PUTs and reaps.
			if r.Method == http.MethodHead {
				return
			}
			if _, err := io.Copy(w, file); err != nil {
				a.log.Error("stream download snapshot", "site", id, "error", err)
			}
		default:
			unlock()
			writeAdminError(w, http.StatusNotFound, "not found")
		}
	}
}

func (a *adminAuth) siteActionError(w http.ResponseWriter, id string, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeAdminError(w, http.StatusNotFound, "site not found")
		return
	}
	a.log.Error("admin site action", "site", id, "error", err)
	writeAdminError(w, http.StatusInternalServerError, "internal error")
}
func (a *adminAuth) refreshCounts(ctx context.Context, d Deps, id string) {
	if err := d.Metrics.RefreshSiteCounts(ctx, d.Store); err != nil {
		a.log.Error("refresh site gauges", "site", id, "error", err)
	}
}

// snapshotSite is called under the same lock as PUT and reaping. A pinned
// root prevents a symlink swap from redirecting reads outside site storage.
func snapshotSite(sites *siteRoutes, row store.Site) (_ *os.File, err error) {
	dataRoot, err := os.OpenRoot(sites.deps.Config.DataDir)
	if err != nil {
		return nil, err
	}
	defer dataRoot.Close()
	parent, err := openSiteDir(dataRoot, "sites")
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	root, err := openSiteDir(parent, row.ID)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := update.VerifyRoot(root, row.ContentGeneration); err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(sites.tmpDir, "dl-"+row.ID+"-*.zip")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			file.Close()
			os.Remove(file.Name())
		}
	}()
	zw := zip.NewWriter(file)
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == "." || name == update.Marker {
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("unsafe site entry %q", name)
		}
		source, _, e := openSiteFile(root, name, false)
		if e != nil {
			return e
		}
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetMode(0600)
		dest, e := zw.CreateHeader(header)
		if e != nil {
			source.Close()
			return e
		}
		_, e = io.Copy(dest, source)
		closeErr := source.Close()
		if e != nil {
			return e
		}
		return closeErr
	})
	if err != nil {
		return nil, err
	}
	if err = zw.Close(); err != nil {
		return nil, err
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return file, nil
}

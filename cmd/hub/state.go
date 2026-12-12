package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// postState updates the live state an agent keeps for its thread: what
// it's doing now, its plan, its progress, its one-line summary. It changes
// in place, so the UI shows the latest without filling the timeline, and it
// never sends a notification.
func (s *Server) postState(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in StateInput
	if !readJSON(w, r, &in) {
		return
	}
	if _, ok := s.ownThread(w, r, id); !ok {
		return
	}
	if in.Summary != nil {
		v := publicLinks.Replace(*in.Summary)
		in.Summary = &v
	}
	t, err := s.store.SetState(r.Context(), id, in)
	if err != nil {
		storeError(w, err)
		return
	}
	s.broker.Publish(Event{Type: "thread", ThreadID: id})
	writeJSON(w, http.StatusOK, s.withInbox(r, id, map[string]any{"thread": t}))
}

// postAttachment stores a file (the raw request body) in the object store
// and indexes it. It doesn't post anything: a message then shows it by
// listing its id in "attachments". Query: name, and author=human for your
// own uploads from the web UI.
func (s *Server) postAttachment(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if s.blobs == nil {
		httpError(w, http.StatusServiceUnavailable, "attachments aren't configured on this hub (HUB_S3_BUCKET)")
		return
	}
	if _, ok := s.ownThread(w, r, id); !ok {
		return
	}
	author := "agent"
	if r.URL.Query().Get("author") == "human" {
		if callerVM(r) != "" {
			httpError(w, http.StatusForbidden, "agents can't upload as the human")
			return
		}
		author = "human"
	}
	name := filepath.Base(strings.TrimSpace(r.URL.Query().Get("name")))
	if name == "" || name == "." || name == "/" {
		name = "file"
	}

	// Spool to disk: it gives the store a known size and a seekable body,
	// and the checksum for the index.
	tmp, err := os.CreateTemp("", "hub-upload-*")
	if err != nil {
		storeError(w, err)
		return
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	h := sha256.New()
	size, err := io.Copy(io.MultiWriter(tmp, h), http.MaxBytesReader(w, r.Body, s.blobs.maxUpload))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			httpError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("file is larger than %d MiB", s.blobs.maxUpload>>20))
			return
		}
		httpError(w, http.StatusBadRequest, "reading upload: "+err.Error())
		return
	}
	if size == 0 {
		httpError(w, http.StatusBadRequest, "empty file")
		return
	}
	ctype := contentType(r.Header.Get("Content-Type"), name, tmp)
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		storeError(w, err)
		return
	}

	p := s.blobs.place(id, name)
	if err := s.blobs.store.Put(r.Context(), p.Bucket, p.Key, ctype, tmp, size); err != nil {
		log.Printf("attachment put %s/%s: %v", p.Bucket, p.Key, err)
		httpError(w, http.StatusBadGateway, "couldn't store the file: "+err.Error())
		return
	}
	a, err := s.store.CreateAttachment(r.Context(), id, author, p, name, ctype, size, hex.EncodeToString(h.Sum(nil)))
	if err != nil {
		s.blobs.store.Delete(r.Context(), p.Bucket, p.Key)
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"attachment": a})
}

// contentType picks a file's type: what the client said, else the file
// extension, else a sniff of its first bytes.
func contentType(declared, name string, f io.ReadSeeker) string {
	if declared != "" && declared != "application/octet-stream" && !strings.HasPrefix(declared, "application/x-www-form-urlencoded") {
		return declared
	}
	if t := mime.TypeByExtension(strings.ToLower(filepath.Ext(name))); t != "" {
		return t
	}
	buf := make([]byte, 512)
	f.Seek(0, io.SeekStart)
	n, _ := io.ReadFull(f, buf)
	return http.DetectContentType(buf[:n])
}

// Types the browser may render inline from the hub's own origin. Anything
// else (HTML, SVG, PDF, ...) could run script as you, so it downloads.
var inlineTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true, "text/plain": true}

func (s *Server) getAttachment(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	a, err := s.store.GetAttachment(r.Context(), id)
	if err != nil {
		storeError(w, err)
		return
	}
	if _, ok := s.ownThread(w, r, a.ThreadID); !ok {
		return
	}
	if s.blobs == nil {
		httpError(w, http.StatusServiceUnavailable, "attachments aren't configured on this hub")
		return
	}
	body, err := s.blobs.store.Get(r.Context(), a.Bucket, a.Key)
	if err != nil {
		if errors.Is(err, ErrBlobNotFound) {
			httpError(w, http.StatusGone, "this file is no longer stored")
			return
		}
		log.Printf("attachment get %s/%s: %v", a.Bucket, a.Key, err)
		httpError(w, http.StatusBadGateway, "couldn't read the file")
		return
	}
	defer body.Close()

	base, _, _ := mime.ParseMediaType(a.ContentType)
	disp := "attachment"
	ctype := a.ContentType
	if inlineTypes[base] && r.URL.Query().Get("download") != "1" {
		disp = "inline"
		if base == "text/plain" {
			ctype = "text/plain; charset=utf-8"
		}
	} else if !inlineTypes[base] {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disp, map[string]string{"filename": a.Name}))
	w.Header().Set("Content-Length", strconv.FormatInt(a.Size, 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("Cache-Control", "private, max-age=86400, immutable")
	io.Copy(w, body)
}

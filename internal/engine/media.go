package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"androidmessenger/engine/internal/rpc"
	"androidmessenger/engine/internal/store"
)

type mediaResult struct {
	Path        string `json:"path"`
	Mime        string `json:"mime"`
	IsThumbnail bool   `json:"is_thumbnail,omitempty"`
}

// getMedia returns a local file for one attachment, downloading and
// decrypting it from Google on first use. Files live in the cache directory,
// which macOS may clear; they're fetched again when needed.
func (e *Engine) getMedia(ctx context.Context, messageID string, index int) (*mediaResult, error) {
	m, raw, err := e.store.GetMessage(ctx, messageID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, rpc.Errorf(rpc.CodeNotFound, "no such message")
	} else if err != nil {
		return nil, err
	}
	// Our own outgoing attachment, not yet echoed back by the phone.
	if m.TmpID != "" && m.ID == m.TmpID && len(m.Attachments) > 0 {
		path := e.outgoingPath(m.TmpID, 0)
		if _, err := os.Stat(path); err == nil {
			return &mediaResult{Path: path, Mime: m.Attachments[0].Mime}, nil
		}
		return nil, rpc.Errorf(rpc.CodeNotFound, "attachment is no longer available")
	}
	var gm gmproto.Message
	if raw == nil || proto.Unmarshal(raw, &gm) != nil {
		return nil, rpc.Errorf(rpc.CodeNotFound, "attachment details are missing")
	}
	infos := gm.GetMessageInfo()
	if index < 0 || index >= len(infos) || infos[index].GetMediaContent() == nil {
		return nil, rpc.Errorf(rpc.CodeNotFound, "no attachment at index %d", index)
	}
	mc := infos[index].GetMediaContent()
	mt := libgm.FormatToMediaType[mc.GetFormat()]
	mimeType := mc.GetMimeType()
	if mimeType == "" {
		mimeType = mt.Format
	}

	id, key, isThumb := mc.GetMediaID(), mc.GetDecryptionKey(), false
	if id == "" {
		id, key, isThumb = mc.GetThumbnailMediaID(), mc.GetThumbnailDecryptionKey(), true
	}
	if id == "" && len(mc.GetMediaData()) > 0 {
		path := e.cachePath(fmt.Sprintf("inline-%s-%d", messageID, index), mimeType, mt.Extension)
		if err := writeAtomic(path, mc.GetMediaData()); err != nil {
			return nil, err
		}
		return &mediaResult{Path: path, Mime: mimeType}, nil
	}
	if id == "" {
		return nil, rpc.Errorf(rpc.CodeNotFound, "the phone hasn't uploaded this attachment yet")
	}

	path := e.cachePath(id, mimeType, mt.Extension)
	if _, err := os.Stat(path); err == nil {
		return &mediaResult{Path: path, Mime: mimeType, IsThumbnail: isThumb}, nil
	}
	cli, err := e.requireClient()
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	body, err := cli.DownloadMedia(callCtx, id, key)
	if err != nil {
		return nil, phoneError(err)
	}
	defer body.Close()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(f, body); err != nil {
		f.Close()
		os.Remove(tmp)
		return nil, phoneError(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return nil, err
	}
	return &mediaResult{Path: path, Mime: mimeType, IsThumbnail: isThumb}, nil
}

func (e *Engine) cachePath(key, mimeType, ext string) string {
	sum := sha256.Sum256([]byte(key))
	if ext == "" {
		if exts, _ := mime.ExtensionsByType(mimeType); len(exts) > 0 {
			ext = exts[0][1:]
		}
	}
	name := hex.EncodeToString(sum[:16])
	if ext != "" {
		name += "." + ext
	}
	return filepath.Join(e.mediaDir(), name)
}

func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

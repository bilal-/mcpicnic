package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type actionMedia struct {
	kind, mime, file, caption string
	size                      uint64
	context                   *waE2E.ContextInfo
	message                   *waE2E.Message
	attachment                interface {
		whatsmeow.DownloadableMessage
		proto.Message
	}
}

func mediaEnvelope(kind string) (*waE2E.Message, interface {
	whatsmeow.DownloadableMessage
	proto.Message
}, whatsmeow.MediaType) {
	switch kind {
	case "image":
		m := &waE2E.ImageMessage{}
		return &waE2E.Message{ImageMessage: m}, m, whatsmeow.MediaImage
	case "video":
		m := &waE2E.VideoMessage{}
		return &waE2E.Message{VideoMessage: m}, m, whatsmeow.MediaVideo
	case "audio":
		m := &waE2E.AudioMessage{}
		return &waE2E.Message{AudioMessage: m}, m, whatsmeow.MediaAudio
	case "sticker":
		m := &waE2E.StickerMessage{}
		return &waE2E.Message{StickerMessage: m}, m, whatsmeow.MediaImage
	case "document":
		m := &waE2E.DocumentMessage{}
		return &waE2E.Message{DocumentMessage: m}, m, whatsmeow.MediaDocument
	}
	return nil, nil, ""
}
func setMediaField(target proto.Message, key protoreflect.Name, value any) {
	v := target.ProtoReflect()
	f := v.Descriptor().Fields().ByName(key)
	if f != nil {
		v.Set(f, protoreflect.ValueOf(value))
	}
}
func safeFilename(s string) string {
	s = path.Base(strings.ReplaceAll(s, "\\", "/"))
	if s == "." || s == "/" || strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return ""
	}
	return bounded(s, 192)
}
func validDirectPath(s string) bool {
	if len(s) > 4096 || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.ContainsAny(s, "\\#\r\n") {
		return false
	}
	u, err := url.ParseRequestURI(s)
	return err == nil && u.Host == "" && u.Scheme == ""
}
func attachmentFrom(m *waE2E.Message) (actionMedia, bool) {
	var a actionMedia
	var src proto.Message
	switch {
	case m.GetImageMessage() != nil:
		x := m.GetImageMessage()
		src = x
		a.kind = "image"
		a.mime = x.GetMimetype()
		a.size = x.GetFileLength()
		a.caption = x.GetCaption()
	case m.GetVideoMessage() != nil:
		x := m.GetVideoMessage()
		src = x
		a.kind = "video"
		a.mime = x.GetMimetype()
		a.size = x.GetFileLength()
		a.caption = x.GetCaption()
	case m.GetAudioMessage() != nil:
		x := m.GetAudioMessage()
		src = x
		a.kind = "audio"
		a.mime = x.GetMimetype()
		a.size = x.GetFileLength()
	case m.GetDocumentMessage() != nil:
		x := m.GetDocumentMessage()
		src = x
		a.kind = "document"
		a.mime = x.GetMimetype()
		a.size = x.GetFileLength()
		a.file = safeFilename(x.GetFileName())
		a.caption = x.GetCaption()
	case m.GetStickerMessage() != nil:
		x := m.GetStickerMessage()
		src = x
		a.kind = "sticker"
		a.mime = x.GetMimetype()
		a.size = x.GetFileLength()
	default:
		return a, false
	}
	if a.size > 1<<53-1 {
		return a, false
	}
	a.context = contentContext(src)
	a.caption = bounded(a.caption, 1024)
	a.mime = bounded(a.mime, 128)
	if mt, _, err := mime.ParseMediaType(a.mime); err != nil || !validMediaKind(a.kind, mt) {
		a.mime = "application/octet-stream"
	}
	a.message, a.attachment, _ = mediaEnvelope(a.kind)
	v := src.ProtoReflect()
	for _, k := range []protoreflect.Name{"directPath", "fileSHA256", "fileEncSHA256", "mediaKey", "fileLength", "PTT", "width", "height", "seconds"} {
		f := v.Descriptor().Fields().ByName(k)
		if f == nil || !v.Has(f) {
			continue
		}
		val := v.Get(f)
		if f.Kind() == protoreflect.BytesKind {
			if len(val.Bytes()) != 32 {
				continue
			}
			val = protoreflect.ValueOfBytes(append([]byte(nil), val.Bytes()...))
		}
		if k == "directPath" && !validDirectPath(val.String()) {
			continue
		}
		a.attachment.ProtoReflect().Set(f, val)
	}
	setMediaField(a.attachment, "mimetype", a.mime)
	if a.file != "" {
		setMediaField(a.attachment, "fileName", a.file)
	}
	if a.caption != "" {
		setMediaField(a.attachment, "caption", a.caption)
	}
	return a, true
}

type actionUploader interface {
	Upload(context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
}

func uploadActionMedia(ctx context.Context, client actionUploader, in opInput) (*waE2E.Message, error) {
	data, err := base64.StdEncoding.Strict().DecodeString(in.Data)
	if err != nil || len(data) == 0 || len(data) > attachmentLimit {
		return nil, invalid
	}
	msg, p, kind := mediaEnvelope(in.MediaType)
	if msg == nil {
		return nil, invalid
	}
	up, err := client.Upload(ctx, data, kind)
	if err != nil {
		return nil, unavailable
	}
	for k, v := range map[protoreflect.Name]any{"URL": up.URL, "directPath": up.DirectPath, "fileSHA256": up.FileSHA256, "fileEncSHA256": up.FileEncSHA256, "mediaKey": up.MediaKey, "fileLength": uint64(len(data)), "mimetype": in.MIME} {
		setMediaField(p, k, v)
	}
	if in.Caption != "" {
		setMediaField(p, "caption", in.Caption)
	}
	if in.Filename != "" {
		setMediaField(p, "fileName", in.Filename)
	}
	if in.VoiceNote {
		setMediaField(p, "PTT", true)
	}
	return msg, nil
}

// The upstream stream can exceed the declared size. Bound every write, seek and
// truncate while the SDK verifies/decrypts the attachment, retaining no disk copy.
type boundedMediaFile struct {
	limit  int
	data   []byte
	offset int64
}

const cipherLimit = attachmentLimit + 32

func (f *boundedMediaFile) capacity() int {
	if f.limit > 0 {
		return f.limit
	}
	return cipherLimit
}
func (f *boundedMediaFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off > int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
func (f *boundedMediaFile) Read(p []byte) (int, error) {
	n, err := f.ReadAt(p, f.offset)
	f.offset += int64(n)
	return n, err
}
func (f *boundedMediaFile) Truncate(n int64) error {
	if n < 0 || n > int64(f.capacity()) {
		return invalid
	}
	if n <= int64(len(f.data)) {
		f.data = f.data[:n]
	} else {
		f.data = append(f.data, make([]byte, int(n)-len(f.data))...)
	}
	return nil
}
func (f *boundedMediaFile) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off > int64(f.capacity()) || len(p) > f.capacity()-int(off) {
		return 0, invalid
	}
	end := off + int64(len(p))
	if end > int64(len(f.data)) {
		if err := f.Truncate(end); err != nil {
			return 0, err
		}
	}
	return copy(f.data[off:end], p), nil
}
func (f *boundedMediaFile) Write(p []byte) (int, error) {
	n, err := f.WriteAt(p, f.offset)
	f.offset += int64(n)
	return n, err
}
func (f *boundedMediaFile) Seek(off int64, whence int) (int64, error) {
	var base int64
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		base = f.offset
	case io.SeekEnd:
		base = int64(len(f.data))
	default:
		return 0, invalid
	}
	if off < -base || off > int64(f.capacity())-base {
		return 0, invalid
	}
	f.offset = base + off
	return f.offset, nil
}

type actionFileStat int64

func (s actionFileStat) Name() string                  { return "attachment" }
func (s actionFileStat) Size() int64                   { return int64(s) }
func (s actionFileStat) Mode() fs.FileMode             { return 0600 }
func (s actionFileStat) ModTime() time.Time            { return time.Time{} }
func (s actionFileStat) IsDir() bool                   { return false }
func (s actionFileStat) Sys() any                      { return nil }
func (f *boundedMediaFile) Stat() (fs.FileInfo, error) { return actionFileStat(len(f.data)), nil }
func downloadActionMedia(ctx context.Context, client *whatsmeow.Client, m *waE2E.Message) (map[string]any, error) {
	if client == nil {
		return nil, accountOffline
	}
	return downloadActionMediaTo(ctx, client, m)
}

const (
	// mediaBudget is how long a download may take from when the request
	// arrived. The hub waits 25 seconds; the rest is left for encoding and
	// returning the file.
	mediaBudget = 20 * time.Second
	// mediaRetryMin is the least time a second attempt needs to be worth
	// starting.
	mediaRetryMin = 6 * time.Second
)

// mediaContext bounds a download to mediaBudget measured from when the
// request arrived.
func mediaContext(ctx context.Context, in opInput) (context.Context, context.CancelFunc) {
	start := in.received
	if start.IsZero() {
		start = time.Now()
	}
	return context.WithDeadline(ctx, start.Add(mediaBudget))
}

type actionMediaDownloader interface {
	DownloadToFile(context.Context, whatsmeow.DownloadableMessage, whatsmeow.File) error
}

func downloadActionMediaTo(ctx context.Context, client actionMediaDownloader, m *waE2E.Message) (map[string]any, error) {
	a, ok := attachmentFrom(m)
	if !ok || a.context.GetExpiration() != 0 || !validDirectPath(a.attachment.GetDirectPath()) || len(a.attachment.GetMediaKey()) != 32 || len(a.attachment.GetFileSHA256()) != sha256.Size || len(a.attachment.GetFileEncSHA256()) != sha256.Size {
		return nil, missing
	}
	if a.size > attachmentLimit {
		return nil, attachmentTooLarge
	}
	if client == nil {
		return nil, accountOffline
	}
	var file *boundedMediaFile
	var err error
	// whatsmeow already tries each CDN host. Retry once more only when every
	// host failed early for a reason that can change, such as a dropped
	// connection, and enough of the caller's deadline is left for a second try.
	for attempt := 0; attempt < 2; attempt++ {
		file = &boundedMediaFile{}
		err = client.DownloadToFile(ctx, a.attachment, file)
		if err == nil || ctx.Err() != nil {
			break
		}
		switch {
		case errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404), errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410):
			return nil, mediaExpired
		case errors.Is(err, invalid):
			// The bounded buffer refuses writes past its capacity.
			return nil, attachmentTooLarge
		case errors.Is(err, whatsmeow.ErrFileLengthMismatch):
			return nil, mediaSizeMismatch
		case errors.Is(err, whatsmeow.ErrInvalidMediaHMAC), errors.Is(err, whatsmeow.ErrInvalidMediaEncSHA256),
			errors.Is(err, whatsmeow.ErrInvalidMediaSHA256), errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403):
			// WhatsApp served the file, but not a usable copy of it.
			return nil, mediaUnavailable
		}
		// A transient failure is retried only with enough time left.
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < mediaRetryMin {
			break
		}
	}
	if err != nil {
		return nil, mediaDownloadFailed
	}
	n := len(file.data)
	if n > attachmentLimit {
		return nil, attachmentTooLarge
	}
	if n == 0 || uint64(n) != a.size && a.size != 0 {
		return nil, mediaSizeMismatch
	}
	return map[string]any{"mime_type": a.mime, "filename": a.file, "size": n, "data_base64": base64.StdEncoding.EncodeToString(file.data)}, nil
}

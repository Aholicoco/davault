package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const mtprotoGetFileLimit = 512 * 1024 // 512 KiB aligned chunk

type mtprotoWorker struct {
	token   string
	apiID   int
	apiHash string

	mu      sync.Mutex
	started bool
	client  *telegram.Client
	api     *tg.Client
	cancel  context.CancelFunc
	done    chan struct{}
}

func (w *mtprotoWorker) ensureStarted(ctx context.Context) (*telegram.Client, *tg.Client, error) {
	w.mu.Lock()
	if w.started && w.api != nil {
		c, a := w.client, w.api
		w.mu.Unlock()
		return c, a, nil
	}
	w.mu.Unlock()

	runCtx, cancel := context.WithCancel(context.Background())
	client := telegram.NewClient(w.apiID, w.apiHash, telegram.Options{
		SessionStorage: &session.StorageMemory{},
	})
	ready := make(chan error, 1)
	done := make(chan struct{})

	go func() {
		defer close(done)
		err := client.Run(runCtx, func(innerCtx context.Context) error {
			if _, err := client.Auth().Bot(innerCtx, w.token); err != nil {
				return fmt.Errorf("bot login failed: %w", err)
			}
			w.mu.Lock()
			w.started = true
			w.client = client
			w.api = client.API()
			w.cancel = cancel
			w.done = done
			w.mu.Unlock()
			ready <- nil
			<-innerCtx.Done()
			return nil
		})
		if err != nil {
			select {
			case ready <- err:
			default:
			}
		}
	}()

	select {
	case err := <-ready:
		if err != nil {
			cancel()
			return nil, nil, err
		}
		w.mu.Lock()
		c, a := w.client, w.api
		w.mu.Unlock()
		return c, a, nil
	case <-ctx.Done():
		cancel()
		return nil, nil, ctx.Err()
	}
}

func (w *mtprotoWorker) close() {
	w.mu.Lock()
	cancel := w.cancel
	done := w.done
	w.started = false
	w.api = nil
	w.client = nil
	w.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
}

type telegramMTProtoDriver struct {
	cfg        TelegramConfig
	rawChanID  int64
	workers    []*mtprotoWorker
	rr         atomic.Uint64
	chanMu     sync.Mutex
	accessHash int64
}

func newTelegramMTProtoDriver(cfg TelegramConfig) (BackendDriver, error) {
	if cfg.APIID <= 0 || strings.TrimSpace(cfg.APIHash) == "" {
		return nil, errors.New("telegram mtproto mode requires api_id and api_hash (or switch mode to http_bot)")
	}
	if cfg.MaxChunkSize <= 0 {
		cfg.MaxChunkSize = DefaultMTProtoMaxChunkSize
	}
	rawID, _ := normalizeChannelID(cfg.ChannelID)
	workers := make([]*mtprotoWorker, len(cfg.BotTokens))
	for i, tok := range cfg.BotTokens {
		workers[i] = &mtprotoWorker{
			token:   tok,
			apiID:   cfg.APIID,
			apiHash: cfg.APIHash,
		}
	}
	return &telegramMTProtoDriver{
		cfg:        cfg,
		rawChanID:  rawID,
		workers:    workers,
		accessHash: cfg.ChannelAccessHash,
	}, nil
}

func (d *telegramMTProtoDriver) Type() string { return "telegram" }

func (d *telegramMTProtoDriver) nextWorker() *mtprotoWorker {
	idx := d.rr.Add(1) - 1
	return d.workers[idx%uint64(len(d.workers))]
}

func (d *telegramMTProtoDriver) resolveChannel(ctx context.Context, api *tg.Client) (*tg.InputChannel, *tg.InputPeerChannel, error) {
	d.chanMu.Lock()
	ah := d.accessHash
	d.chanMu.Unlock()

	if ah != 0 {
		return &tg.InputChannel{ChannelID: d.rawChanID, AccessHash: ah},
			&tg.InputPeerChannel{ChannelID: d.rawChanID, AccessHash: ah}, nil
	}

	res, err := api.ChannelsGetChannels(ctx, []tg.InputChannelClass{
		&tg.InputChannel{ChannelID: d.rawChanID, AccessHash: 0},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("resolve telegram channel %d (set channel_access_hash if required): %w", d.rawChanID, err)
	}
	var chats []tg.ChatClass
	switch v := res.(type) {
	case *tg.MessagesChats:
		chats = v.Chats
	case *tg.MessagesChatsSlice:
		chats = v.Chats
	}
	for _, ch := range chats {
		if c, ok := ch.(*tg.Channel); ok && c.ID == d.rawChanID {
			d.chanMu.Lock()
			d.accessHash = c.AccessHash
			d.chanMu.Unlock()
			return &tg.InputChannel{ChannelID: c.ID, AccessHash: c.AccessHash},
				&tg.InputPeerChannel{ChannelID: c.ID, AccessHash: c.AccessHash}, nil
		}
	}
	return nil, nil, fmt.Errorf("telegram channel %d not found in ChannelsGetChannels response", d.rawChanID)
}

func (d *telegramMTProtoDriver) pace(ctx context.Context) error {
	if d.cfg.RateLimitMS <= 0 {
		return nil
	}
	t := time.NewTimer(time.Duration(d.cfg.RateLimitMS) * time.Millisecond)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func randomInt64() int64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return int64(binary.LittleEndian.Uint64(b[:]))
}

func extractSentDoc(updates tg.UpdatesClass) (msgID int, doc *tg.Document, err error) {
	var list []tg.UpdateClass
	switch u := updates.(type) {
	case *tg.Updates:
		list = u.Updates
	case *tg.UpdatesCombined:
		list = u.Updates
	}
	for _, item := range list {
		var msg tg.MessageClass
		switch ev := item.(type) {
		case *tg.UpdateNewChannelMessage:
			msg = ev.Message
		case *tg.UpdateNewMessage:
			msg = ev.Message
		}
		m, ok := msg.(*tg.Message)
		if !ok {
			continue
		}
		md, ok := m.Media.(*tg.MessageMediaDocument)
		if !ok {
			continue
		}
		if d, ok := md.Document.(*tg.Document); ok {
			return m.ID, d, nil
		}
	}
	return 0, nil, errors.New("telegram sendMedia did not return a document message")
}

func (d *telegramMTProtoDriver) uploadPart(ctx context.Context, filename, caption string, r io.Reader, size int64) (*tgPartRef, error) {
	if err := d.pace(ctx); err != nil {
		return nil, err
	}
	w := d.nextWorker()
	_, api, err := w.ensureStarted(ctx)
	if err != nil {
		return nil, err
	}
	_, peer, err := d.resolveChannel(ctx, api)
	if err != nil {
		return nil, err
	}

	u := uploader.NewUploader(api)
	var inputFile tg.InputFileClass
	for attempt := 0; attempt < 3; attempt++ {
		inputFile, err = u.Upload(ctx, uploader.NewUpload(filename, r, size))
		if err == nil {
			break
		}
		handled, fwErr := tgerr.FloodWait(ctx, err)
		if !handled {
			return nil, fmt.Errorf("mtproto upload: %w", err)
		}
		if fwErr != nil {
			return nil, fwErr
		}
	}
	if err != nil {
		return nil, err
	}

	media := &tg.InputMediaUploadedDocument{
		File:      inputFile,
		ForceFile: true,
		MimeType:  "application/octet-stream",
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeFilename{FileName: filename},
		},
	}

	var updates tg.UpdatesClass
	for attempt := 0; attempt < 3; attempt++ {
		updates, err = api.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
			Peer:     peer,
			Media:    media,
			Message:  caption,
			RandomID: randomInt64(),
			Silent:   true,
		})
		if err == nil {
			break
		}
		handled, fwErr := tgerr.FloodWait(ctx, err)
		if !handled {
			return nil, fmt.Errorf("mtproto sendMedia: %w", err)
		}
		if fwErr != nil {
			return nil, fwErr
		}
	}
	if err != nil {
		return nil, err
	}

	msgID, doc, err := extractSentDoc(updates)
	if err != nil {
		return nil, err
	}
	return &tgPartRef{
		MsgID:      msgID,
		DocID:      doc.ID,
		AccessHash: doc.AccessHash,
		FileRefB64: base64.StdEncoding.EncodeToString(doc.FileReference),
		DCID:       doc.DCID,
		Size:       doc.Size,
	}, nil
}

func (d *telegramMTProtoDriver) Put(ctx context.Context, key string, r io.Reader, size int64) (*PutResult, error) {
	baseName := path.Base(strings.ReplaceAll(key, "\\", "/"))
	if baseName == "" || baseName == "." {
		baseName = "object.bin"
	}

	var parts []tgPartRef
	var total int64

	if size >= 0 && size <= d.cfg.MaxChunkSize {
		part, err := d.uploadPart(ctx, baseName, key, r, size)
		if err != nil {
			return nil, err
		}
		parts = append(parts, *part)
		total = size
	} else {
		remaining := size
		for idx := 0; ; idx++ {
			limit := d.cfg.MaxChunkSize
			if remaining >= 0 && remaining < limit {
				limit = remaining
			}
			partName := fmt.Sprintf("%s.part%03d", baseName, idx)
			caption := fmt.Sprintf("%s#part%d", key, idx)
			pr := io.LimitReader(r, limit)
			if remaining < 0 {
				buf, err := io.ReadAll(pr)
				if err != nil {
					return nil, err
				}
				if len(buf) == 0 && idx > 0 {
					break
				}
				part, err := d.uploadPart(ctx, partName, caption, bytes.NewReader(buf), int64(len(buf)))
				if err != nil {
					return nil, err
				}
				parts = append(parts, *part)
				total += int64(len(buf))
				if int64(len(buf)) < limit {
					break
				}
				continue
			}
			part, err := d.uploadPart(ctx, partName, caption, pr, limit)
			if err != nil {
				return nil, err
			}
			parts = append(parts, *part)
			total += limit
			remaining -= limit
			if remaining <= 0 {
				break
			}
		}
	}

	refJSON, err := json.Marshal(tgRemoteRef{
		Mode:      TelegramModeMTProto,
		ChannelID: d.cfg.ChannelID,
		Parts:     parts,
	})
	if err != nil {
		return nil, err
	}
	return &PutResult{RemoteRef: string(refJSON), Size: total}, nil
}

func (d *telegramMTProtoDriver) refreshPartFileRef(ctx context.Context, api *tg.Client, part *tgPartRef) error {
	ch, _, err := d.resolveChannel(ctx, api)
	if err != nil {
		return err
	}
	res, err := api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: ch,
		ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: part.MsgID}},
	})
	if err != nil {
		return err
	}
	var msgs []tg.MessageClass
	switch v := res.(type) {
	case *tg.MessagesChannelMessages:
		msgs = v.Messages
	case *tg.MessagesMessages:
		msgs = v.Messages
	case *tg.MessagesMessagesSlice:
		msgs = v.Messages
	}
	for _, mc := range msgs {
		m, ok := mc.(*tg.Message)
		if !ok || m.ID != part.MsgID {
			continue
		}
		if md, ok := m.Media.(*tg.MessageMediaDocument); ok {
			if doc, ok := md.Document.(*tg.Document); ok {
				part.DocID = doc.ID
				part.AccessHash = doc.AccessHash
				part.FileRefB64 = base64.StdEncoding.EncodeToString(doc.FileReference)
				part.DCID = doc.DCID
				part.Size = doc.Size
				return nil
			}
		}
	}
	return fmt.Errorf("telegram message %d document not found during file_reference refresh", part.MsgID)
}

func (d *telegramMTProtoDriver) downloadPartRange(ctx context.Context, part tgPartRef, offset, length int64) ([]byte, error) {
	w := d.nextWorker()
	client, api, err := w.ensureStarted(ctx)
	if err != nil {
		return nil, err
	}

	readOnce := func(p tgPartRef) ([]byte, error) {
		fileRef, _ := base64.StdEncoding.DecodeString(p.FileRefB64)
		loc := &tg.InputDocumentFileLocation{
			ID:            p.DocID,
			AccessHash:    p.AccessHash,
			FileReference: fileRef,
		}
		dlAPI := api
		if p.DCID > 0 {
			if inv, dcErr := client.DC(ctx, p.DCID, 1); dcErr == nil {
				defer inv.Close()
				dlAPI = tg.NewClient(inv)
			}
		}
		alignedOff, skipPrefix, fetchLen := alignTelegramRange(offset, length)
		var buf bytes.Buffer
		cur := alignedOff
		var remaining int64 = -1
		if fetchLen > 0 {
			remaining = fetchLen
		}
		for {
			reqLimit := mtprotoGetFileLimit
			res, err := dlAPI.UploadGetFile(ctx, &tg.UploadGetFileRequest{
				Location: loc,
				Offset:   cur,
				Limit:    reqLimit,
				Precise:  true,
			})
			if err != nil {
				return nil, err
			}
			uf, ok := res.(*tg.UploadFile)
			if !ok {
				return nil, fmt.Errorf("unexpected upload.getFile result type %T", res)
			}
			chunk := uf.Bytes
			if len(chunk) == 0 {
				break
			}
			buf.Write(chunk)
			cur += int64(len(chunk))
			if remaining >= 0 {
				remaining -= int64(len(chunk))
				if remaining <= 0 {
					break
				}
			}
			if len(chunk) < reqLimit {
				break
			}
		}
		raw := buf.Bytes()
		if skipPrefix >= int64(len(raw)) {
			return nil, nil
		}
		raw = raw[skipPrefix:]
		if length > 0 && int64(len(raw)) > length {
			raw = raw[:length]
		}
		return raw, nil
	}

	data, err := readOnce(part)
	if err != nil && tgerr.Is(err, "FILE_REFERENCE_EXPIRED") {
		if refErr := d.refreshPartFileRef(ctx, api, &part); refErr != nil {
			return nil, fmt.Errorf("refresh file_reference failed: %w (orig: %v)", refErr, err)
		}
		return readOnce(part)
	}
	return data, err
}

func (d *telegramMTProtoDriver) GetRange(ctx context.Context, key string, remoteRef string, offset int64, length int64) (io.ReadCloser, error) {
	ref, err := parseTGRemoteRef(remoteRef)
	if err != nil {
		return nil, err
	}
	slices := selectOverlappingParts(ref.Parts, offset, length)
	if len(slices) == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	var out bytes.Buffer
	for _, sl := range slices {
		chunk, err := d.downloadPartRange(ctx, sl.part, sl.offset, sl.length)
		if err != nil {
			return nil, err
		}
		out.Write(chunk)
	}
	return io.NopCloser(bytes.NewReader(out.Bytes())), nil
}

func (d *telegramMTProtoDriver) Delete(ctx context.Context, key string, remoteRef string) error {
	ref, err := parseTGRemoteRef(remoteRef)
	if err != nil {
		return err
	}
	var ids []int
	for _, p := range ref.Parts {
		if p.MsgID > 0 {
			ids = append(ids, p.MsgID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	w := d.nextWorker()
	_, api, err := w.ensureStarted(ctx)
	if err != nil {
		return err
	}
	ch, _, err := d.resolveChannel(ctx, api)
	if err != nil {
		return err
	}
	_, err = api.ChannelsDeleteMessages(ctx, &tg.ChannelsDeleteMessagesRequest{
		Channel: ch,
		ID:      ids,
	})
	return err
}

func (d *telegramMTProtoDriver) Stat(ctx context.Context, key string, remoteRef string) (int64, error) {
	ref, err := parseTGRemoteRef(remoteRef)
	if err != nil {
		return 0, err
	}
	return ref.totalSize(), nil
}

func (d *telegramMTProtoDriver) TestConnection(ctx context.Context) error {
	for i, w := range d.workers {
		c, api, err := w.ensureStarted(ctx)
		if err != nil {
			return fmt.Errorf("bot[%d] mtproto start failed: %w", i, err)
		}
		st, err := c.Auth().Status(ctx)
		if err != nil || !st.Authorized {
			return fmt.Errorf("bot[%d] unauthorized: %v", i, err)
		}
		if i == 0 {
			ch, _, err := d.resolveChannel(ctx, api)
			if err != nil {
				return err
			}
			if _, err := api.ChannelsGetFullChannel(ctx, ch); err != nil {
				return fmt.Errorf("channel getFullChannel failed: %w", err)
			}
		}
	}
	return nil
}

func (d *telegramMTProtoDriver) PutPinnedManifest(ctx context.Context, data []byte) (*PutResult, error) {
	part, err := d.uploadPart(ctx, ManifestFilename, "DaVault Manifest Snapshot", bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	w := d.nextWorker()
	_, api, err := w.ensureStarted(ctx)
	if err != nil {
		return nil, err
	}
	_, peer, err := d.resolveChannel(ctx, api)
	if err != nil {
		return nil, err
	}
	_, err = api.MessagesUpdatePinnedMessage(ctx, &tg.MessagesUpdatePinnedMessageRequest{
		Peer:   peer,
		ID:     part.MsgID,
		Silent: true,
	})
	if err != nil {
		return nil, fmt.Errorf("mtproto pin manifest: %w", err)
	}
	refJSON, _ := json.Marshal(tgRemoteRef{
		Mode:      TelegramModeMTProto,
		ChannelID: d.cfg.ChannelID,
		Parts:     []tgPartRef{*part},
	})
	return &PutResult{RemoteRef: string(refJSON), Size: int64(len(data))}, nil
}

func (d *telegramMTProtoDriver) GetPinnedManifest(ctx context.Context) ([]byte, error) {
	w := d.nextWorker()
	_, api, err := w.ensureStarted(ctx)
	if err != nil {
		return nil, err
	}
	ch, _, err := d.resolveChannel(ctx, api)
	if err != nil {
		return nil, err
	}
	full, err := api.ChannelsGetFullChannel(ctx, ch)
	if err != nil {
		return nil, fmt.Errorf("channels.getFullChannel: %w", err)
	}
	cf, ok := full.FullChat.(*tg.ChannelFull)
	if !ok {
		return nil, errors.New("unexpected full chat type")
	}
	pinnedID, ok := cf.GetPinnedMsgID()
	if !ok || pinnedID <= 0 {
		return nil, errors.New("no pinned manifest message found in telegram channel")
	}
	part := tgPartRef{MsgID: pinnedID}
	if err := d.refreshPartFileRef(ctx, api, &part); err != nil {
		return nil, err
	}
	return d.downloadPartRange(ctx, part, 0, part.Size)
}

func (d *telegramMTProtoDriver) Close() error {
	for _, w := range d.workers {
		w.close()
	}
	return nil
}

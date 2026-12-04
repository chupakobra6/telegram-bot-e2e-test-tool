package mtproto

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/telegram/message"
	"github.com/gotd/td/telegram/message/peer"
	"github.com/gotd/td/telegram/message/styling"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/config"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/state"
)

type Client struct {
	cfg config.Config
}

type AuthStatus struct {
	Authorized bool
}

type Session struct {
	raw    *tg.Client
	sender *message.Sender
	cache  map[string]resolvedTarget
	selfID int64

	mu              sync.Mutex
	nextActionAt    time.Time
	nextRPCAt       time.Time
	floodWaits      int
	transportFloods int
	floodEvents     []FloodEvent

	actionSpacing  time.Duration
	rpcSpacing     time.Duration
	pinnedTTL      time.Duration
	pinnedCache    map[pinnedCacheKey]pinnedCacheEntry
	retryFloodWait bool
}

type resolvedTarget struct {
	Raw       string
	Display   string
	PeerID    int64
	InputPeer tg.InputPeerClass
}

type pinnedCacheEntry struct {
	pinned    *state.PinnedMessage
	fetchedAt time.Time
}

type pinnedCacheKey struct {
	peerID          int64
	messageThreadID int
}

type Stats struct {
	FloodWaits      int
	TransportFloods int
}

type FloodEvent struct {
	At        time.Time
	Operation string
	Kind      string
	Delay     time.Duration
	Error     string
}

const (
	maxFloodWaitRetries     = 3
	defaultRPCTimeout       = 20 * time.Second
	defaultClickRPCTimeout  = 10 * time.Second
	defaultMediaRPCTimeout  = 90 * time.Second
	defaultDialogRPCTimeout = 30 * time.Second
)

func New(cfg config.Config) *Client {
	return &Client{cfg: cfg}
}

func (c *Client) Login(ctx context.Context, in *os.File, out *os.File) error {
	if err := c.cfg.ValidateLogin(); err != nil {
		return err
	}
	if err := ensureSessionDir(c.cfg.SessionPath); err != nil {
		return err
	}
	client := c.newTelegramClient()
	reader := bufio.NewReader(in)
	_, _ = fmt.Fprintf(out, "starting MTProto login for %s\n", maskPhone(c.cfg.Phone))
	_, _ = fmt.Fprintln(out, "connecting to Telegram...")
	return client.Run(ctx, func(runCtx context.Context) error {
		status, err := client.Auth().Status(runCtx)
		if err != nil {
			return fmt.Errorf("auth status: %w", err)
		}
		if status.Authorized {
			_, _ = fmt.Fprintln(out, "session already authorized")
			return nil
		}

		_, _ = fmt.Fprintf(out, "connected, authenticating as %s\n", maskPhone(c.cfg.Phone))
		_, _ = fmt.Fprintln(out, "requesting login code...")
		sentCodeClass, err := client.Auth().SendCode(runCtx, c.cfg.Phone, auth.SendCodeOptions{})
		if err != nil {
			return fmt.Errorf("send code: %w", err)
		}

		sentCode, ok := sentCodeClass.(*tg.AuthSentCode)
		if !ok {
			if success, ok := sentCodeClass.(*tg.AuthSentCodeSuccess); ok {
				_ = success
				_, _ = fmt.Fprintln(out, "login successful")
				return nil
			}
			return fmt.Errorf("unexpected sent code type %T", sentCodeClass)
		}

		_, _ = fmt.Fprintf(out, "code requested via %s\n", sentCodeTypeSummary(sentCode))
		code, err := promptLine(out, reader, "code: ")
		if err != nil {
			return fmt.Errorf("read code: %w", err)
		}

		if _, err := client.Auth().SignIn(runCtx, c.cfg.Phone, code, sentCode.PhoneCodeHash); err != nil {
			if errors.Is(err, auth.ErrPasswordAuthNeeded) {
				password := strings.TrimSpace(c.cfg.Password)
				if password == "" {
					_, _ = fmt.Fprintln(out, "two-factor authentication is enabled")
					password, err = promptLine(out, reader, "password: ")
					if err != nil {
						return fmt.Errorf("read password: %w", err)
					}
				}
				if _, err := client.Auth().Password(runCtx, password); err != nil {
					return fmt.Errorf("sign in with password: %w", err)
				}
			} else {
				return fmt.Errorf("sign in: %w", err)
			}
		}

		_, _ = fmt.Fprintln(out, "login successful")
		return nil
	})
}

func (c *Client) AuthStatus(ctx context.Context) (AuthStatus, error) {
	if c.cfg.AppID == 0 {
		return AuthStatus{}, fmt.Errorf("TG_E2E_APP_ID is required")
	}
	if strings.TrimSpace(c.cfg.AppHash) == "" {
		return AuthStatus{}, fmt.Errorf("TG_E2E_APP_HASH is required")
	}
	if strings.TrimSpace(c.cfg.SessionPath) == "" {
		return AuthStatus{}, fmt.Errorf("TG_E2E_SESSION_PATH is required")
	}
	if err := ensureSessionDir(c.cfg.SessionPath); err != nil {
		return AuthStatus{}, err
	}
	client := c.newTelegramClient()
	var status AuthStatus
	err := client.Run(ctx, func(runCtx context.Context) error {
		authStatus, err := client.Auth().Status(runCtx)
		if err != nil {
			return fmt.Errorf("auth status: %w", err)
		}
		status.Authorized = authStatus.Authorized
		return nil
	})
	if err != nil {
		return AuthStatus{}, err
	}
	return status, nil
}

func (c *Client) RunAuthorized(ctx context.Context, fn func(context.Context, *Session) error) error {
	if err := c.cfg.ValidateRuntime(); err != nil {
		return err
	}
	if err := ensureSessionDir(c.cfg.SessionPath); err != nil {
		return err
	}
	client := c.newTelegramClient()
	return client.Run(ctx, func(runCtx context.Context) error {
		status, err := client.Auth().Status(runCtx)
		if err != nil {
			return fmt.Errorf("auth status: %w", err)
		}
		if !status.Authorized {
			return unauthorizedRuntimeError(c.cfg.SessionPath)
		}
		session := &Session{
			raw:            tg.NewClient(client),
			sender:         message.NewSender(tg.NewClient(client)),
			cache:          map[string]resolvedTarget{},
			actionSpacing:  c.cfg.ActionSpacing,
			rpcSpacing:     c.cfg.RPCSpacing,
			pinnedTTL:      c.cfg.PinnedCacheTTL,
			pinnedCache:    map[pinnedCacheKey]pinnedCacheEntry{},
			retryFloodWait: true,
		}
		if status.User != nil {
			session.selfID = status.User.ID
		}
		return fn(runCtx, session)
	})
}

func (s *Session) SelfID() int64 {
	return s.selfID
}

func (s *Session) ResolveUserID(ctx context.Context, chat string) (int64, error) {
	target, err := s.resolveTarget(ctx, chat)
	if err != nil {
		return 0, err
	}
	user, ok := target.InputPeer.(*tg.InputPeerUser)
	if !ok {
		return 0, fmt.Errorf("chat %q is not a private user peer", chat)
	}
	return user.UserID, nil
}

func unauthorizedRuntimeError(sessionPath string) error {
	if sessionFileExists(sessionPath) {
		return fmt.Errorf("telegram session is not authorized: session file exists at %s, but Telegram requires re-login; run `tg-e2e-tool login` again", sessionPath)
	}
	return fmt.Errorf("telegram session is not authorized: no valid Telegram session is available; run `tg-e2e-tool login`")
}

func (s *Session) SendText(ctx context.Context, chat string, messageThreadID int, text string) error {
	target, err := s.resolveTarget(ctx, chat)
	if err != nil {
		return err
	}
	return s.performRPC(ctx, "send_text", true, func(callCtx context.Context) error {
		_, err := topicBuilder(s.sender, target.InputPeer, messageThreadID).Text(callCtx, text)
		return err
	})
}

func (s *Session) EditText(ctx context.Context, chat string, _ int, messageID int, text string) error {
	target, err := s.resolveTarget(ctx, chat)
	if err != nil {
		return err
	}
	return s.performRPC(ctx, "edit_text", true, func(callCtx context.Context) error {
		_, err := s.raw.MessagesEditMessage(callCtx, &tg.MessagesEditMessageRequest{
			Peer:    target.InputPeer,
			ID:      messageID,
			Message: text,
		})
		return err
	})
}

func (s *Session) SendPhoto(ctx context.Context, chat string, messageThreadID int, path string, caption string) error {
	target, err := s.resolveTarget(ctx, chat)
	if err != nil {
		return err
	}
	builder := topicBuilder(s.sender, target.InputPeer, messageThreadID).Upload(message.FromPath(path))
	return s.performRPC(ctx, "send_photo", true, func(callCtx context.Context) error {
		if strings.TrimSpace(caption) == "" {
			_, err = builder.Photo(callCtx)
		} else {
			_, err = builder.Photo(callCtx, styling.Plain(caption))
		}
		return err
	})
}

func (s *Session) SendPhotoGroup(ctx context.Context, chat string, messageThreadID int, paths []string, caption string) error {
	target, err := s.resolveTarget(ctx, chat)
	if err != nil {
		return err
	}
	return s.performRPC(ctx, "send_photo_group", true, func(callCtx context.Context) error {
		builder := topicBuilder(s.sender, target.InputPeer, messageThreadID)
		media := make([]message.MultiMediaOption, 0, len(paths))
		for _, path := range paths {
			file, err := builder.Upload(message.FromPath(path)).AsInputFile(callCtx)
			if err != nil {
				return err
			}
			if strings.TrimSpace(caption) == "" {
				media = append(media, message.UploadedPhoto(file))
			} else {
				media = append(media, message.UploadedPhoto(file, styling.Plain(caption)))
			}
		}
		_, err := builder.Album(callCtx, media[0], media[1:]...)
		return err
	})
}

func (s *Session) SendDocument(ctx context.Context, chat string, messageThreadID int, path string, caption string) error {
	target, err := s.resolveTarget(ctx, chat)
	if err != nil {
		return err
	}
	filename, mimeType := documentMetadata(path)
	return s.performRPC(ctx, "send_document", true, func(callCtx context.Context) error {
		builder := topicBuilder(s.sender, target.InputPeer, messageThreadID)
		file, uploadErr := builder.Upload(message.FromPath(path)).AsInputFile(callCtx)
		if uploadErr != nil {
			return uploadErr
		}

		document := message.File(file).Filename(filename).MIME(mimeType)
		if strings.TrimSpace(caption) == "" {
			_, err = builder.Media(callCtx, document)
		} else {
			document = message.File(file, styling.Plain(caption)).Filename(filename).MIME(mimeType)
			_, err = builder.Media(callCtx, document)
		}
		return err
	})
}

func documentMetadata(path string) (string, string) {
	filename := filepath.Base(path)
	extension := strings.ToLower(filepath.Ext(filename))

	if extension == ".docx" {
		return filename, "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	}
	if mimeType := mime.TypeByExtension(extension); mimeType != "" {
		return filename, mimeType
	}
	return filename, "application/octet-stream"
}

func (s *Session) SendVoice(ctx context.Context, chat string, messageThreadID int, path string) error {
	target, err := s.resolveTarget(ctx, chat)
	if err != nil {
		return err
	}
	return s.performRPC(ctx, "send_voice", true, func(callCtx context.Context) error {
		_, err := topicBuilder(s.sender, target.InputPeer, messageThreadID).Upload(message.FromPath(path)).Voice(callCtx)
		return err
	})
}

func (s *Session) SendAudio(ctx context.Context, chat string, messageThreadID int, path string) error {
	target, err := s.resolveTarget(ctx, chat)
	if err != nil {
		return err
	}
	return s.performRPC(ctx, "send_audio", true, func(callCtx context.Context) error {
		_, err := topicBuilder(s.sender, target.InputPeer, messageThreadID).Upload(message.FromPath(path)).Audio(callCtx)
		return err
	})
}

func (s *Session) ClickButton(ctx context.Context, chat string, _ int, messageID int, data []byte) error {
	target, err := s.resolveTarget(ctx, chat)
	if err != nil {
		return err
	}
	return s.performRPC(ctx, "click_button", true, func(callCtx context.Context) error {
		_, err := s.raw.MessagesGetBotCallbackAnswer(callCtx, &tg.MessagesGetBotCallbackAnswerRequest{
			Peer:  target.InputPeer,
			MsgID: messageID,
			Data:  data,
		})
		if isIgnorableClickButtonError(err) {
			return nil
		}
		return err
	})
}

func (s *Session) DeleteMessages(ctx context.Context, chat string, _ int, messageIDs []int) error {
	if len(messageIDs) == 0 {
		return nil
	}
	target, err := s.resolveTarget(ctx, chat)
	if err != nil {
		return err
	}
	for _, chunk := range intChunks(messageIDs, 100) {
		if err := s.performRPC(ctx, "delete_messages", true, func(callCtx context.Context) error {
			switch peer := target.InputPeer.(type) {
			case *tg.InputPeerChannel:
				_, err := s.raw.ChannelsDeleteMessages(callCtx, &tg.ChannelsDeleteMessagesRequest{
					Channel: &tg.InputChannel{ChannelID: peer.ChannelID, AccessHash: peer.AccessHash},
					ID:      chunk,
				})
				return err
			default:
				_, err := s.raw.MessagesDeleteMessages(callCtx, &tg.MessagesDeleteMessagesRequest{
					Revoke: true,
					ID:     chunk,
				})
				return err
			}
		}); err != nil {
			return fmt.Errorf("delete messages %v: %w", chunk, err)
		}
	}
	return nil
}

func (s *Session) SyncChat(ctx context.Context, chat string, messageThreadID int, limit int) (state.ChatState, error) {
	target, err := s.resolveTarget(ctx, chat)
	if err != nil {
		return state.ChatState{}, err
	}
	var result tg.MessagesMessagesClass
	err = s.performRPC(ctx, syncOperation(messageThreadID), false, func(callCtx context.Context) error {
		var callErr error
		if messageThreadID > 0 {
			result, callErr = s.raw.MessagesGetReplies(callCtx, topicRepliesRequest(target, messageThreadID, limit))
		} else {
			result, callErr = s.raw.MessagesGetHistory(callCtx, historyRequest(target, limit))
		}
		return callErr
	})
	if err != nil {
		return state.ChatState{}, err
	}
	entities := historyEntities(result)
	messages := historyMessages(result)
	visible := make([]state.VisibleMessage, 0, len(messages))
	for _, msgClass := range messages {
		switch msg := msgClass.(type) {
		case *tg.Message:
			normalized := normalizeMessage(*msg, entities)
			visible = append(visible, normalized)
		case *tg.MessageService:
			normalized := normalizeServiceMessage(*msg, entities)
			visible = append(visible, normalized)
		}
	}
	pinned, err := s.lookupPinned(ctx, target, messageThreadID, visible)
	if err != nil {
		return state.ChatState{}, err
	}
	if pinned != nil {
		for i := range visible {
			if visible[i].ID == pinned.MessageID {
				visible[i].Pinned = true
				break
			}
		}
	}
	sort.Slice(visible, func(i, j int) bool { return visible[i].ID < visible[j].ID })
	return state.ChatState{
		Target:          target.Raw,
		ResolvedAs:      target.Display,
		PeerID:          target.PeerID,
		MessageThreadID: messageThreadID,
		SyncedAt:        time.Now().UTC(),
		Messages:        visible,
		Pinned:          pinned,
	}, nil
}

func topicBuilder(sender *message.Sender, inputPeer tg.InputPeerClass, messageThreadID int) *message.Builder {
	requestBuilder := sender.To(inputPeer)
	builder := &requestBuilder.Builder
	if messageThreadID > 0 {
		return builder.Reply(messageThreadID)
	}
	return builder
}

func syncOperation(messageThreadID int) string {
	if messageThreadID > 0 {
		return "sync_topic"
	}
	return "sync_history"
}

func historyRequest(target resolvedTarget, limit int) *tg.MessagesGetHistoryRequest {
	return &tg.MessagesGetHistoryRequest{
		Peer:       target.InputPeer,
		OffsetID:   0,
		OffsetDate: 0,
		AddOffset:  0,
		Limit:      limit,
		MaxID:      0,
		MinID:      0,
		Hash:       0,
	}
}

func topicRepliesRequest(target resolvedTarget, messageThreadID int, limit int) *tg.MessagesGetRepliesRequest {
	return &tg.MessagesGetRepliesRequest{
		Peer:       target.InputPeer,
		MsgID:      messageThreadID,
		OffsetID:   0,
		OffsetDate: 0,
		AddOffset:  0,
		Limit:      limit,
		MaxID:      0,
		MinID:      0,
		Hash:       0,
	}
}

func (s *Session) resolveTarget(ctx context.Context, raw string) (resolvedTarget, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return resolvedTarget{}, fmt.Errorf("target chat is empty")
	}
	if cached, ok := s.cache[raw]; ok {
		return cached, nil
	}
	if id, err := strconv.ParseInt(raw, 10, 64); err == nil {
		target, err := s.resolveNumeric(ctx, id, raw)
		if err != nil {
			return resolvedTarget{}, err
		}
		s.cache[raw] = target
		return target, nil
	}

	username := strings.TrimPrefix(raw, "@")
	var resolved *tg.ContactsResolvedPeer
	err := s.performRPC(ctx, "resolve_username", false, func(callCtx context.Context) error {
		var callErr error
		resolved, callErr = s.raw.ContactsResolveUsername(callCtx, &tg.ContactsResolveUsernameRequest{
			Username: username,
		})
		return callErr
	})
	if err != nil {
		return resolvedTarget{}, fmt.Errorf("resolve username %q: %w", raw, err)
	}
	entities := peer.EntitiesFromResult(resolved)
	inputPeer, err := entities.ExtractPeer(resolved.Peer)
	if err != nil {
		return resolvedTarget{}, err
	}

	target := resolvedTarget{
		Raw:       raw,
		Display:   "@" + username,
		InputPeer: inputPeer,
		PeerID:    peerClassID(resolved.Peer),
	}
	s.cache[raw] = target
	s.cache[strconv.FormatInt(target.PeerID, 10)] = target
	return target, nil
}

func withFloodWaitRetry(ctx context.Context, fn func() error) error {
	return withFloodWaitRetrySleep(ctx, sleepContext, fn)
}

func withFloodWaitRetrySleep(ctx context.Context, sleeper func(context.Context, time.Duration) error, fn func() error) error {
	var lastErr error
	for attempt := 0; attempt < maxFloodWaitRetries; attempt++ {
		if attempt > 0 {
			if delay, ok := floodWaitDelay(lastErr); ok {
				if err := sleeper(ctx, delay); err != nil {
					return err
				}
			}
		}
		if err := fn(); err != nil {
			lastErr = err
			if _, ok := floodWaitDelay(err); ok && attempt < maxFloodWaitRetries-1 {
				continue
			}
			return err
		}
		return nil
	}
	return lastErr
}

func floodWaitDelay(err error) (time.Duration, bool) {
	delay, ok := tgerr.AsFloodWait(err)
	if !ok {
		return 0, false
	}
	if delay <= 0 {
		return time.Second, true
	}
	return delay, true
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func intChunks(values []int, size int) [][]int {
	if size <= 0 || len(values) == 0 {
		return nil
	}
	chunks := make([][]int, 0, (len(values)+size-1)/size)
	for start := 0; start < len(values); start += size {
		end := start + size
		if end > len(values) {
			end = len(values)
		}
		chunks = append(chunks, values[start:end])
	}
	return chunks
}

func (s *Session) performRPC(ctx context.Context, operation string, outgoing bool, fn func(context.Context) error) error {
	if outgoing {
		if err := s.beforeOutgoingAction(ctx); err != nil {
			return err
		}
	}
	attempt := func() error {
		if err := s.beforeRPC(ctx); err != nil {
			return err
		}
		callCtx, cancel := context.WithTimeout(ctx, rpcTimeoutForOperation(operation))
		defer cancel()
		return fn(callCtx)
	}

	var err error
	if s.floodWaitRetryEnabled() {
		err = withFloodWaitRetrySleep(ctx, func(ctx context.Context, delay time.Duration) error {
			s.noteFloodWait(operation, delay)
			return sleepContext(ctx, delay)
		}, attempt)
	} else {
		err = attempt()
		if delay, ok := floodWaitDelay(err); ok {
			s.noteFloodWait(operation, delay)
		}
	}
	if isTransportFlood(err) {
		s.noteTransportFlood(operation, err)
	}
	return err
}

func rpcTimeoutForOperation(operation string) time.Duration {
	switch operation {
	case "click_button":
		return defaultClickRPCTimeout
	case "send_photo", "send_photo_group", "send_document", "send_voice", "send_audio":
		return defaultMediaRPCTimeout
	case "get_dialogs":
		return defaultDialogRPCTimeout
	default:
		return defaultRPCTimeout
	}
}

func (s *Session) beforeOutgoingAction(ctx context.Context) error {
	delay := s.reserveActionSlot(time.Now())
	if delay <= 0 {
		return nil
	}
	return sleepContext(ctx, delay)
}

func (s *Session) beforeRPC(ctx context.Context) error {
	delay := s.reserveRPCSlot(time.Now())
	if delay <= 0 {
		return nil
	}
	return sleepContext(ctx, delay)
}

func (s *Session) reserveActionSlot(now time.Time) time.Duration {
	if s.actionSpacing <= 0 {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.nextActionAt.IsZero() || s.nextActionAt.Before(now) {
		s.nextActionAt = now
	}
	delay := s.nextActionAt.Sub(now)
	s.nextActionAt = s.nextActionAt.Add(s.actionSpacing)
	return delay
}

func (s *Session) reserveRPCSlot(now time.Time) time.Duration {
	if s.rpcSpacing <= 0 {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.nextRPCAt.IsZero() || s.nextRPCAt.Before(now) {
		s.nextRPCAt = now
	}
	delay := s.nextRPCAt.Sub(now)
	s.nextRPCAt = s.nextRPCAt.Add(s.rpcSpacing)
	return delay
}

func (s *Session) noteFloodWait(operation string, delay time.Duration) {
	if delay <= 0 {
		delay = time.Second
	}
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.floodWaits++
	s.appendFloodEventLocked(FloodEvent{
		At:        now.UTC(),
		Operation: operation,
		Kind:      "flood_wait",
		Delay:     delay,
	})

	nextRPCAt := now.Add(delay + s.rpcSpacing)
	if nextRPCAt.After(s.nextRPCAt) {
		s.nextRPCAt = nextRPCAt
	}
	nextActionAt := now.Add(delay + s.actionSpacing)
	if nextActionAt.After(s.nextActionAt) {
		s.nextActionAt = nextActionAt
	}
}

func (s *Session) noteTransportFlood(operation string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transportFloods++
	s.appendFloodEventLocked(FloodEvent{
		At:        time.Now().UTC(),
		Operation: operation,
		Kind:      "transport_flood",
		Error:     err.Error(),
	})
}

func (s *Session) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Stats{
		FloodWaits:      s.floodWaits,
		TransportFloods: s.transportFloods,
	}
}

func (s *Session) FloodEvents() []FloodEvent {
	s.mu.Lock()
	defer s.mu.Unlock()

	events := make([]FloodEvent, len(s.floodEvents))
	copy(events, s.floodEvents)
	return events
}

func (s *Session) ConfigurePacing(actionSpacing time.Duration, rpcSpacing time.Duration, pinnedTTL time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.actionSpacing = actionSpacing
	s.rpcSpacing = rpcSpacing
	s.pinnedTTL = pinnedTTL
}

func (s *Session) SetFloodWaitRetry(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retryFloodWait = enabled
}

func (s *Session) floodWaitRetryEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retryFloodWait
}

func (s *Session) appendFloodEventLocked(event FloodEvent) {
	s.floodEvents = append(s.floodEvents, event)
	if len(s.floodEvents) > 128 {
		s.floodEvents = append([]FloodEvent(nil), s.floodEvents[len(s.floodEvents)-128:]...)
	}
}

func (s *Session) Cooldown(ctx context.Context, extra time.Duration) error {
	now := time.Now()

	s.mu.Lock()
	waitUntil := now
	if s.nextActionAt.After(waitUntil) {
		waitUntil = s.nextActionAt
	}
	if s.nextRPCAt.After(waitUntil) {
		waitUntil = s.nextRPCAt
	}
	s.mu.Unlock()

	delay := waitUntil.Sub(now) + extra
	if delay <= 0 {
		return nil
	}
	return sleepContext(ctx, delay)
}

func isTransportFlood(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "transport flood")
}

func isBotResponseTimeout(err error) bool {
	if err == nil {
		return false
	}
	return tgerr.Is(err, "BOT_RESPONSE_TIMEOUT")
}

func isIgnorableClickButtonError(err error) bool {
	if err == nil {
		return false
	}
	return isBotResponseTimeout(err)
}

func isTimeoutLikeError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "i/o timeout")
}

func (s *Session) resolveNumeric(ctx context.Context, id int64, raw string) (resolvedTarget, error) {
	if cached, ok := s.cache[strconv.FormatInt(id, 10)]; ok {
		return cached, nil
	}
	entities, err := s.loadAllDialogEntities(ctx)
	if err != nil {
		return resolvedTarget{}, err
	}
	if user, ok := entities.User(id); ok {
		target := resolvedTarget{
			Raw:       raw,
			Display:   usernameOrID(user.Username, id),
			InputPeer: user.AsInputPeer(),
			PeerID:    id,
		}
		s.cache[raw] = target
		return target, nil
	}
	if chat, ok := entities.Chat(id); ok {
		target := resolvedTarget{
			Raw:       raw,
			Display:   chat.Title,
			InputPeer: &tg.InputPeerChat{ChatID: id},
			PeerID:    id,
		}
		s.cache[raw] = target
		return target, nil
	}
	if channel, ok := entities.Channel(id); ok {
		target := resolvedTarget{
			Raw:       raw,
			Display:   usernameOrID(channel.Username, id),
			InputPeer: &tg.InputPeerChannel{ChannelID: id, AccessHash: channel.AccessHash},
			PeerID:    id,
		}
		s.cache[raw] = target
		return target, nil
	}
	return resolvedTarget{}, fmt.Errorf("numeric peer id %d was not found in known dialogs; use @username first", id)
}

func normalizeMessage(msg tg.Message, entities peer.Entities) state.VisibleMessage {
	sender, senderID := messageSender(msg.Out, msg.GetFromID, entities)
	return state.VisibleMessage{
		ID:        msg.ID,
		Sender:    sender,
		SenderID:  senderID,
		Outgoing:  msg.Out,
		Kind:      normalizeKind(msg.Media),
		Text:      messageText(msg),
		Pinned:    msg.Pinned,
		Timestamp: time.Unix(int64(msg.Date), 0).UTC(),
		Buttons:   extractButtons(msg),
	}
}

func normalizeServiceMessage(msg tg.MessageService, entities peer.Entities) state.VisibleMessage {
	sender, senderID := messageSender(msg.Out, msg.GetFromID, entities)
	return state.VisibleMessage{
		ID:        msg.ID,
		Sender:    sender,
		SenderID:  senderID,
		Outgoing:  msg.Out,
		Kind:      "service",
		Text:      serviceActionText(msg.Action),
		Timestamp: time.Unix(int64(msg.Date), 0).UTC(),
	}
}

func messageSender(out bool, getFromID func() (tg.PeerClass, bool), entities peer.Entities) (string, int64) {
	sender := "peer"
	var senderID int64
	if out {
		sender = "self"
	}
	if from, ok := getFromID(); ok {
		senderID = peerClassID(from)
		if !out {
			if user, ok := extractUser(entities, from); ok && user.Bot {
				sender = "bot"
			}
		}
	}
	return sender, senderID
}

func messageText(msg tg.Message) string {
	if text := strings.TrimSpace(msg.Message); text != "" {
		return text
	}
	switch msg.Media.(type) {
	case *tg.MessageMediaPhoto:
		return "[photo]"
	case *tg.MessageMediaDocument:
		return documentPlaceholder(msg.Media)
	case *tg.MessageMediaUnsupported:
		return "[unsupported media]"
	default:
		return ""
	}
}

func serviceActionText(action tg.MessageActionClass) string {
	switch typed := action.(type) {
	case *tg.MessageActionPinMessage:
		return "[service] message pinned"
	case nil:
		return "[service]"
	default:
		return "[service] " + typed.TypeName()
	}
}

func historyEntities(result tg.MessagesMessagesClass) peer.Entities {
	modified, ok := result.AsModified()
	if !ok {
		return peer.Entities{}
	}
	chats := tg.ChatClassArray(modified.GetChats())
	return peer.NewEntities(
		tg.UserClassArray(modified.GetUsers()).UserToMap(),
		chats.ChatToMap(),
		chats.ChannelToMap(),
	)
}

func historyMessages(result tg.MessagesMessagesClass) []tg.MessageClass {
	modified, ok := result.AsModified()
	if !ok {
		return nil
	}
	return modified.GetMessages()
}

func dialogEntities(result tg.MessagesDialogsClass) peer.Entities {
	modified, ok := result.AsModified()
	if !ok {
		return peer.Entities{}
	}
	chats := tg.ChatClassArray(modified.GetChats())
	return peer.NewEntities(
		tg.UserClassArray(modified.GetUsers()).UserToMap(),
		chats.ChatToMap(),
		chats.ChannelToMap(),
	)
}

func normalizeKind(media tg.MessageMediaClass) string {
	switch typed := media.(type) {
	case *tg.MessageMediaPhoto:
		return "photo"
	case *tg.MessageMediaDocument:
		return documentKind(typed)
	case nil:
		return "text"
	default:
		return "media"
	}
}

func documentKind(media *tg.MessageMediaDocument) string {
	if media == nil {
		return "document"
	}
	if media.Voice {
		return "voice"
	}
	if media.Round {
		return "round_video"
	}
	if media.Video {
		return "video"
	}
	if document, ok := media.GetDocument(); ok {
		if doc, ok := document.(*tg.Document); ok {
			for _, attr := range doc.Attributes {
				audio, ok := attr.(*tg.DocumentAttributeAudio)
				if !ok {
					continue
				}
				if audio.Voice {
					return "voice"
				}
				return "audio"
			}
		}
	}
	return "document"
}

func documentPlaceholder(media tg.MessageMediaClass) string {
	typed, ok := media.(*tg.MessageMediaDocument)
	if !ok {
		return "[document]"
	}
	switch documentKind(typed) {
	case "voice":
		return "[voice]"
	case "audio":
		return "[audio]"
	case "video":
		return "[video]"
	case "round_video":
		return "[round video]"
	default:
		return "[document]"
	}
}

func extractButtons(msg tg.Message) [][]state.InlineButton {
	markup, ok := msg.GetReplyMarkup()
	if !ok {
		return nil
	}
	inlineMarkup, ok := markup.(*tg.ReplyInlineMarkup)
	if !ok {
		return nil
	}
	rows := make([][]state.InlineButton, 0, len(inlineMarkup.Rows))
	for _, row := range inlineMarkup.Rows {
		buttons := make([]state.InlineButton, 0, len(row.Buttons))
		for _, button := range row.Buttons {
			switch typed := button.(type) {
			case *tg.KeyboardButtonCallback:
				buttons = append(buttons, state.InlineButton{
					Text:         typed.Text,
					Kind:         "callback",
					CallbackData: base64.StdEncoding.EncodeToString(typed.Data),
				})
			case *tg.KeyboardButtonURL:
				buttons = append(buttons, state.InlineButton{
					Text: typed.Text,
					Kind: "url",
				})
			default:
				buttons = append(buttons, state.InlineButton{
					Text: buttonLabel(button),
					Kind: "unsupported",
				})
			}
		}
		rows = append(rows, buttons)
	}
	return rows
}

func buttonLabel(button tg.KeyboardButtonClass) string {
	switch typed := button.(type) {
	case interface{ GetText() string }:
		return typed.GetText()
	default:
		return fmt.Sprintf("%T", button)
	}
}

func extractUser(entities peer.Entities, from tg.PeerClass) (*tg.User, bool) {
	userPeer, ok := from.(*tg.PeerUser)
	if !ok {
		return nil, false
	}
	return entities.User(userPeer.UserID)
}

func peerClassID(peerClass tg.PeerClass) int64 {
	switch peer := peerClass.(type) {
	case *tg.PeerUser:
		return peer.UserID
	case *tg.PeerChat:
		return peer.ChatID
	case *tg.PeerChannel:
		return peer.ChannelID
	default:
		return 0
	}
}

func usernameOrID(username string, id int64) string {
	if strings.TrimSpace(username) != "" {
		return "@" + username
	}
	return strconv.FormatInt(id, 10)
}

func ensureSessionDir(path string) error {
	dir := filepath.Dir(path)
	if dir == "." || dir == "" {
		return nil
	}
	return os.MkdirAll(dir, 0o755)
}

func sessionFileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

func (c *Client) newTelegramClient() *telegram.Client {
	return telegram.NewClient(c.cfg.AppID, c.cfg.AppHash, telegram.Options{
		SessionStorage: &session.FileStorage{Path: c.cfg.SessionPath},
		Resolver:       dcs.Plain(dcs.PlainOptions{Dial: proxyAwareDialContext}),
	})
}

func promptLine(out *os.File, reader *bufio.Reader, label string) (string, error) {
	_, _ = fmt.Fprint(out, label)
	line, err := reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func maskPhone(phone string) string {
	trimmed := strings.TrimSpace(phone)
	if len(trimmed) <= 4 {
		return trimmed
	}
	return trimmed[:2] + strings.Repeat("*", max(0, len(trimmed)-4)) + trimmed[len(trimmed)-2:]
}

func sentCodeTypeSummary(sentCode *tg.AuthSentCode) string {
	switch sentCode.Type.(type) {
	case *tg.AuthSentCodeTypeApp:
		return "Telegram app"
	case *tg.AuthSentCodeTypeSMS:
		return "SMS"
	case *tg.AuthSentCodeTypeCall:
		return "phone call"
	case *tg.AuthSentCodeTypeFlashCall:
		return "flash call"
	case *tg.AuthSentCodeTypeMissedCall:
		return "missed call"
	case *tg.AuthSentCodeTypeEmailCode:
		return "email"
	case *tg.AuthSentCodeTypeSetUpEmailRequired:
		return "email setup required"
	case *tg.AuthSentCodeTypeFragmentSMS:
		return "fragment SMS"
	default:
		return fmt.Sprintf("%T", sentCode.Type)
	}
}

func (s *Session) lookupPinned(ctx context.Context, target resolvedTarget, messageThreadID int, visible []state.VisibleMessage) (*state.PinnedMessage, error) {
	if pinned := pinnedFromVisible(visible); pinned != nil {
		s.storePinnedCache(target.PeerID, messageThreadID, pinned)
		return clonePinnedMessage(pinned), nil
	}
	if !visibleHasPinnedRefreshSignal(visible) {
		if pinned, ok := s.loadPinnedCache(target.PeerID, messageThreadID, time.Now()); ok {
			return pinned, nil
		}
	}

	var result tg.MessagesMessagesClass
	err := s.performRPC(ctx, "search_pinned", false, func(callCtx context.Context) error {
		var callErr error
		result, callErr = s.raw.MessagesSearch(callCtx, pinnedSearchRequest(target, messageThreadID))
		return callErr
	})
	if err != nil {
		return nil, fmt.Errorf("load pinned messages: %w", err)
	}

	entities := historyEntities(result)
	var newest *state.VisibleMessage
	for _, msgClass := range historyMessages(result) {
		msg, ok := msgClass.(*tg.Message)
		if !ok {
			continue
		}
		normalized := normalizeMessage(*msg, entities)
		if newest == nil || normalized.ID > newest.ID {
			copy := normalized
			newest = &copy
		}
	}
	if newest == nil {
		s.storePinnedCache(target.PeerID, messageThreadID, nil)
		return nil, nil
	}
	pinned := &state.PinnedMessage{
		MessageID: newest.ID,
		Text:      newest.Text,
		Buttons:   cloneButtons(newest.Buttons),
	}
	s.storePinnedCache(target.PeerID, messageThreadID, pinned)
	return clonePinnedMessage(pinned), nil
}

func pinnedSearchRequest(target resolvedTarget, messageThreadID int) *tg.MessagesSearchRequest {
	request := &tg.MessagesSearchRequest{
		Peer:   target.InputPeer,
		Q:      "",
		Filter: &tg.InputMessagesFilterPinned{},
		Limit:  10,
	}
	if messageThreadID > 0 {
		request.SetTopMsgID(messageThreadID)
	}
	return request
}

func pinnedFromVisible(visible []state.VisibleMessage) *state.PinnedMessage {
	for _, msg := range visible {
		if !msg.Pinned {
			continue
		}
		return &state.PinnedMessage{
			MessageID: msg.ID,
			Text:      msg.Text,
			Buttons:   cloneButtons(msg.Buttons),
		}
	}
	return nil
}

func visibleHasPinnedRefreshSignal(visible []state.VisibleMessage) bool {
	for _, msg := range visible {
		if msg.Pinned {
			return true
		}
		if msg.Kind == "service" && msg.Text == "[service] message pinned" {
			return true
		}
	}
	return false
}

func clonePinnedMessage(pinned *state.PinnedMessage) *state.PinnedMessage {
	if pinned == nil {
		return nil
	}
	copy := *pinned
	copy.Buttons = cloneButtons(pinned.Buttons)
	return &copy
}

func cloneButtons(buttons [][]state.InlineButton) [][]state.InlineButton {
	if len(buttons) == 0 {
		return nil
	}
	cloned := make([][]state.InlineButton, len(buttons))
	for i := range buttons {
		if len(buttons[i]) == 0 {
			continue
		}
		cloned[i] = append([]state.InlineButton(nil), buttons[i]...)
	}
	return cloned
}

func (s *Session) loadPinnedCache(peerID int64, messageThreadID int, now time.Time) (*state.PinnedMessage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, ok := s.pinnedCache[pinnedCacheKey{peerID: peerID, messageThreadID: messageThreadID}]
	if !ok || now.Sub(entry.fetchedAt) > s.effectivePinnedTTL() {
		return nil, false
	}
	return clonePinnedMessage(entry.pinned), true
}

func (s *Session) storePinnedCache(peerID int64, messageThreadID int, pinned *state.PinnedMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pinnedCache == nil {
		s.pinnedCache = map[pinnedCacheKey]pinnedCacheEntry{}
	}
	s.pinnedCache[pinnedCacheKey{peerID: peerID, messageThreadID: messageThreadID}] = pinnedCacheEntry{
		pinned:    clonePinnedMessage(pinned),
		fetchedAt: time.Now(),
	}
}

func (s *Session) effectivePinnedTTL() time.Duration {
	if s.pinnedTTL <= 0 {
		return 45 * time.Second
	}
	return s.pinnedTTL
}

func (s *Session) loadAllDialogEntities(ctx context.Context) (peer.Entities, error) {
	combined := peer.NewEntities(map[int64]*tg.User{}, map[int64]*tg.Chat{}, map[int64]*tg.Channel{})
	offsetPeer := tg.InputPeerClass(&tg.InputPeerEmpty{})
	offsetID := 0
	offsetDate := 0

	for {
		var result tg.MessagesDialogsClass
		err := s.performRPC(ctx, "get_dialogs", false, func(callCtx context.Context) error {
			var callErr error
			result, callErr = s.raw.MessagesGetDialogs(callCtx, &tg.MessagesGetDialogsRequest{
				ExcludePinned: false,
				OffsetDate:    offsetDate,
				OffsetID:      offsetID,
				OffsetPeer:    offsetPeer,
				Limit:         100,
				Hash:          0,
			})
			return callErr
		})
		if err != nil {
			return peer.Entities{}, fmt.Errorf("load dialogs: %w", err)
		}

		modified, ok := result.AsModified()
		if !ok {
			break
		}
		chats := tg.ChatClassArray(modified.GetChats())
		chunk := peer.NewEntities(
			tg.UserClassArray(modified.GetUsers()).UserToMap(),
			chats.ChatToMap(),
			chats.ChannelToMap(),
		)
		combined.Fill(chunk.Users(), chunk.Chats(), chunk.Channels())

		messages := modified.GetMessages()
		if len(messages) == 0 {
			break
		}
		lastMessage, ok := messages[len(messages)-1].(*tg.Message)
		if !ok {
			break
		}
		offsetID = lastMessage.ID
		offsetDate = lastMessage.Date
		offsetPeer = inputPeerFromMessagePeer(lastMessage.PeerID, combined)
		if offsetPeer == nil || len(messages) < 100 {
			break
		}
	}

	return combined, nil
}

func inputPeerFromMessagePeer(peerClass tg.PeerClass, entities peer.Entities) tg.InputPeerClass {
	switch typed := peerClass.(type) {
	case *tg.PeerUser:
		if user, ok := entities.User(typed.UserID); ok {
			return user.AsInputPeer()
		}
	case *tg.PeerChat:
		return &tg.InputPeerChat{ChatID: typed.ChatID}
	case *tg.PeerChannel:
		if channel, ok := entities.Channel(typed.ChannelID); ok {
			return &tg.InputPeerChannel{ChannelID: typed.ChannelID, AccessHash: channel.AccessHash}
		}
	}
	return nil
}

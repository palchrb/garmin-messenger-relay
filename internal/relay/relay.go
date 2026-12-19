package relay

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	gm "github.com/palchrb/garmin-messenger-relay/internal/hermes"
)

var emailRegexp = regexp.MustCompile(`[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}`)

// Relay listens for incoming Garmin messages, forwards them via email,
// and routes email replies back to Garmin Messenger.
type Relay struct {
	cfg      *Config
	auth     *gm.HermesAuth
	api      *gm.HermesAPI
	sr       *gm.HermesSignalR
	mailer   *Mailer
	store    *MsgStore
	imap     *IMAPClient
	alerter  *Alerter
	health   *health
	log      *slog.Logger
}

// New creates a new Relay. Call Run() to start it.
func New(cfg *Config, log *slog.Logger) (*Relay, error) {
	sessDir := cfg.Garmin.SessionDir
	if sessDir == "" {
		sessDir = "./sessions"
	}

	auth := gm.NewHermesAuth(
		gm.WithSessionDir(sessDir),
		gm.WithLogger(log),
	)

	api := gm.NewHermesAPI(auth, gm.WithAPILogger(log))
	sr := gm.NewHermesSignalR(auth, gm.WithSignalRLogger(log))
	mailer := NewMailer(cfg.SMTP)

	store, err := NewMsgStore(sessDir, cfg.IMAP.ReplyWindowDays)
	if err != nil {
		return nil, fmt.Errorf("loading message store: %w", err)
	}

	r := &Relay{
		cfg:     cfg,
		auth:    auth,
		api:     api,
		sr:      sr,
		mailer:  mailer,
		store:   store,
		alerter: NewAlerter(cfg.Alerts, mailer, log),
		health:  newHealth(nil),
		log:     log,
	}

	if cfg.IMAPEnabled() {
		r.imap = NewIMAPClient(cfg.IMAP, log, r.alerter)
	}

	return r, nil
}

// Resume loads the saved Garmin session from disk.
func (r *Relay) Resume(ctx context.Context) error {
	return r.auth.Resume(ctx)
}

// Run starts the SignalR listener (and IMAP poller if configured) and
// blocks until ctx is cancelled.
func (r *Relay) Run(ctx context.Context) error {
	// Validate session with a lightweight API call.
	if _, err := r.api.GetConversations(ctx, gm.WithLimit(1)); err != nil {
		r.alerter.Send(AlertSessionExpired,
			"Garmin session expired",
			fmt.Sprintf("The relay could not connect to Garmin Messenger.\n"+
				"Error: %v\n\nRun 'garmin-messenger-relay login' to re-authenticate.", err))
		return fmt.Errorf("connecting to Garmin Messenger: %w\n\nRun 'garmin-messenger-relay login' to authenticate", err)
	}

	r.log.Info("Connected to Garmin Messenger", "phone", r.cfg.Garmin.Phone)

	r.sr.OnMessage(func(msg gm.MessageModel) {
		r.handleMessage(msg)
	})

	// Alert only if SignalR stays disconnected for 5 minutes — brief
	// reconnects are normal and should not trigger email alerts.
	var disconnectTimer *time.Timer
	var disconnectMu sync.Mutex

	r.sr.OnOpen(func() {
		r.log.Info("SignalR connected")
		r.health.setConnected(true)
		disconnectMu.Lock()
		if disconnectTimer != nil {
			disconnectTimer.Stop()
			disconnectTimer = nil
		}
		disconnectMu.Unlock()
	})

	r.sr.OnClose(func() {
		r.log.Warn("SignalR disconnected — will reconnect automatically")
		r.health.setConnected(false)
		disconnectMu.Lock()
		if disconnectTimer == nil {
			disconnectTimer = time.AfterFunc(5*time.Minute, func() {
				r.alerter.Send(AlertSignalRDisconnect,
					"Garmin SignalR disconnected for 5+ minutes",
					"The relay has been unable to reconnect to Garmin Messenger for over 5 minutes.\n\n"+
						"Check the logs or run 'garmin-messenger-relay status'.")
			})
		}
		disconnectMu.Unlock()
	})

	r.sr.OnError(func(err error) {
		r.log.Error("SignalR error", "error", err)
	})

	r.log.Info("Listening for Garmin messages", "default_recipients", r.cfg.Forwarding.DefaultRecipients)

	if r.cfg.Health.Listen != "" {
		go serveHealth(ctx, r.cfg.Health.Listen, r.health, r.log)
	}

	// Start IMAP listener for inbound replies in a separate goroutine.
	if r.imap != nil {
		go r.imap.Start(ctx)
		go r.processReplies(ctx)
		r.log.Info("IMAP reply listener started", "host", r.cfg.IMAP.Host)
	}

	if err := r.sr.Start(ctx); err != nil && ctx.Err() == nil {
		return fmt.Errorf("SignalR: %w", err)
	}
	return nil
}

// Stop shuts down the SignalR connection.
func (r *Relay) Stop() {
	r.sr.Stop()
	r.api.Close()
}

// processReplies drains the IMAP reply channel and handles each reply.
func (r *Relay) processReplies(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case reply := <-r.imap.Replies:
			r.handleReply(ctx, reply)
		}
	}
}

// handleReply sends an email reply back to the originating Garmin conversation.
func (r *Relay) handleReply(ctx context.Context, reply InboundReply) {
	sent, ok := r.store.Lookup(reply.InReplyTo)
	if !ok {
		r.log.Info("Reply to unknown/expired message, ignoring", "in_reply_to", reply.InReplyTo, "from", reply.From)
		return
	}

	// Verify the reply came from the expected recipient.
	if !strings.EqualFold(reply.From, sent.RecipientEmail) {
		r.log.Warn("reply sender mismatch — ignoring",
			"from", reply.From,
			"expected", sent.RecipientEmail)
		return
	}

	r.log.Info("Received email reply, forwarding to Garmin",
		"from", reply.From,
		"conversation_id", sent.ConversationID,
		"attachments", len(reply.Attachments),
	)

	to := []string{sent.SenderPhone}
	caption := strings.TrimSpace(reply.TextBody)

	// Prefix with sender name so the inReach user knows who replied.
	// All replies appear to come from the relay's phone number, so
	// without this the inReach user cannot tell senders apart.
	if caption != "" {
		sender := reply.FromName
		if sender == "" {
			sender = reply.From
		}
		caption = sender + ": " + caption
	}

	if len(reply.Attachments) > 0 {
		captionSent := false
		for _, att := range reply.Attachments {
			c := ""
			if !captionSent {
				c = caption
			}
			if err := r.forwardAttachmentToGarmin(ctx, to, att, c); err != nil {
				r.log.Error("failed to forward attachment to Garmin",
					"filename", att.Filename, "err", err)
			} else if c != "" {
				captionSent = true
			}
		}
		// If all attachments failed, send the text as a standalone message.
		if !captionSent && caption != "" {
			if _, err := r.api.SendMessage(ctx, to, caption); err != nil {
				r.log.Error("failed to send reply text to Garmin", "err", err)
			}
		}
	} else if caption != "" {
		// Text-only reply (no attachments).
		if _, err := r.api.SendMessage(ctx, to, caption); err != nil {
			r.log.Error("failed to send reply text to Garmin", "err", err)
		}
	}
}

// forwardAttachmentToGarmin transcodes an inbound email attachment to a
// Garmin-compatible format and sends it via the Hermes API.
// The caption is included as the message body (visible on Garmin devices).
func (r *Relay) forwardAttachmentToGarmin(ctx context.Context, to []string, att InboundAttachment, caption string) error {
	ct := strings.ToLower(att.ContentType)
	switch {
	case strings.HasPrefix(ct, "image/"):
		avif, err := transcodeImageToAVIF(ctx, att.Data)
		if err != nil {
			return fmt.Errorf("transcoding image to AVIF: %w", err)
		}
		_, err = r.api.SendMediaMessage(ctx, to, caption, avif, gm.MediaTypeImageAvif)
		return err

	case strings.HasPrefix(ct, "audio/"):
		ogg, err := transcodeAudioToOGG(ctx, att.Data)
		if err != nil {
			return fmt.Errorf("transcoding audio to OGG: %w", err)
		}
		durationMs, _ := getAudioDurationMs(ctx, ogg)
		var opts []gm.SendMessageOption
		if durationMs > 0 {
			ms := int(durationMs)
			opts = append(opts, gm.WithMediaMetadata(gm.MediaMetadata{DurationMs: &ms}))
		}
		_, err = r.api.SendMediaMessage(ctx, to, caption, ogg, gm.MediaTypeAudioOgg, opts...)
		return err

	default:
		return fmt.Errorf("unsupported attachment type %q", att.ContentType)
	}
}

// handleMessage processes an incoming Garmin message and forwards it by email.
func (r *Relay) handleMessage(msg gm.MessageModel) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	r.log.Info("Received Garmin message",
		"msg_id", msg.MessageID,
		"conversation_id", msg.ConversationID,
		"from", derefStr(msg.From),
	)

	// Skip reaction messages — not meaningful as email.
	if msg.MessageType.IsReaction() {
		r.log.Debug("Skipping reaction message")
		return
	}

	body := r.buildEmailBody(msg)
	caption := derefStr(msg.MessageBody)

	// Determine recipients.
	recipients := r.resolveRecipients(caption)
	if len(recipients) == 0 {
		r.log.Warn("No recipients configured — dropping message")
		return
	}

	// Generate a unique Message-ID so replies can be matched back.
	msgID := fmt.Sprintf("<gmr-%s-%s-%08x@garmin-messenger-relay.local>",
		msg.ConversationID, msg.MessageID, rand.Uint32())

	emailMsg := Message{
		To:        recipients,
		Subject:   r.buildSubject(msg),
		Body:      body,
		MessageID: msgID,
	}

	// Attach media if present.
	if msg.MediaID != nil && r.cfg.Forwarding.ForwardMedia {
		att, err := r.downloadMedia(ctx, msg)
		if err != nil {
			r.log.Error("Failed to download media", "error", err)
			emailMsg.Body += "\n\n[Media attachment could not be downloaded: " + err.Error() + "]"
		} else {
			emailMsg.Attachments = append(emailMsg.Attachments, *att)
		}
	}

	if err := r.mailer.Send(emailMsg); err != nil {
		r.log.Error("Failed to send email", "error", err, "recipients", recipients)
		return
	}

	r.log.Info("Email forwarded", "recipients", recipients, "subject", emailMsg.Subject)

	// Store mapping so inbound replies can be routed back.
	if r.cfg.IMAPEnabled() {
		for _, recipient := range recipients {
			_ = r.store.Add(SentMessage{
				MessageID:      msgID,
				ConversationID: msg.ConversationID,
				SenderPhone:    derefStr(msg.From),
				RecipientEmail: recipient,
				SentAt:         time.Now(),
			})
		}
	}

	// Mark message as delivered.
	r.sr.MarkAsDelivered(msg.ConversationID, msg.MessageID)
}

// buildSubject constructs the email subject line.
// Format: [InReach] +47... • 2025-03-28 14:32:15 • image.avif
func (r *Relay) buildSubject(msg gm.MessageModel) string {
	from := derefStr(msg.From)
	if from == "" {
		from = "(unknown)"
	}

	ts := time.Now()
	if msg.SentAt != nil {
		ts = *msg.SentAt
	}

	subject := fmt.Sprintf("[InReach] %s \u2022 %s", from, ts.Format("2006-01-02 15:04:05"))
	if r.cfg.Forwarding.MarkSatellite && msg.SentVia != nil && *msg.SentVia == gm.SentViaSatellite {
		subject = "\U0001F6F0\uFE0F " + subject
	}

	if msg.MediaType != nil {
		switch *msg.MediaType {
		case gm.MediaTypeImageAvif:
			subject += " \u2022 image.avif"
		case gm.MediaTypeAudioOgg:
			subject += " \u2022 audio.ogg"
		}
	}

	return subject
}

// buildEmailBody constructs the plain-text email body from a message.
func (r *Relay) buildEmailBody(msg gm.MessageModel) string {
	var sb strings.Builder

	from := derefStr(msg.From)
	if from == "" {
		from = "(unknown)"
	}

	ts := time.Now()
	if msg.SentAt != nil {
		ts = *msg.SentAt
	}

	fmt.Fprintf(&sb, "From: %s\n", from)

	// Caption / text body
	caption := derefStr(msg.MessageBody)
	if caption != "" && r.cfg.Forwarding.ForwardText {
		fmt.Fprintf(&sb, "Caption: %s\n", caption)
	} else {
		sb.WriteString("Caption: (empty)\n")
	}

	// Location
	if msg.UserLocation != nil && r.cfg.Forwarding.ForwardLocation {
		loc := msg.UserLocation
		lat := derefFloat64(loc.LatitudeDegrees)
		lon := derefFloat64(loc.LongitudeDegrees)

		if lat != 0 || lon != 0 {
			fmt.Fprintf(&sb, "Location: %.6f, %.6f\n", lat, lon)
			fmt.Fprintf(&sb, "Map: https://www.openstreetmap.org/?mlat=%.6f&mlon=%.6f#map=14/%.6f/%.6f&layers=P\n",
				lat, lon, lat, lon)
		}

		if alt := derefFloat64(loc.ElevationMeters); alt != 0 {
			fmt.Fprintf(&sb, "Altitude: %.1f m\n", alt)
		}
	}

	fmt.Fprintf(&sb, "Sent: %s\n", ts.Format("2006-01-02 15:04:05"))
	if msg.SentVia != nil {
		fmt.Fprintf(&sb, "Sent via: %s\n", *msg.SentVia)
	}
	fmt.Fprintf(&sb, "Message ID: %s\n", msg.MessageID)

	// Attachment info
	if msg.MediaType != nil {
		switch *msg.MediaType {
		case gm.MediaTypeImageAvif:
			sb.WriteString("Attachment: image.avif\n")
		case gm.MediaTypeAudioOgg:
			sb.WriteString("Attachment: audio.ogg\n")
		}
	}

	return sb.String()
}

// resolveRecipients returns the list of email recipients for a message.
// If caption_routing is enabled, email addresses are parsed from the caption.
func (r *Relay) resolveRecipients(caption string) []string {
	captionEmails := r.cfg.Forwarding.CaptionRouting && caption != ""
	var parsed []string
	if captionEmails {
		parsed = emailRegexp.FindAllString(caption, -1)
	}

	if len(parsed) > 0 && r.cfg.Forwarding.CaptionRoutingReplacesDefault {
		return unique(parsed)
	}

	all := append([]string{}, r.cfg.Forwarding.DefaultRecipients...)
	all = append(all, parsed...)
	return unique(all)
}

// downloadMedia fetches the media attachment from Garmin and returns an Attachment
// in its original format (AVIF for images, OGG for audio).
func (r *Relay) downloadMedia(ctx context.Context, msg gm.MessageModel) (*Attachment, error) {
	if msg.MediaID == nil || msg.MediaType == nil {
		return nil, fmt.Errorf("message has no media")
	}

	// Resolve message UUID required by the download API.
	msgUUID, err := r.resolveMediaUUID(ctx, msg)
	if err != nil {
		return nil, err
	}

	data, err := r.api.DownloadMedia(ctx, msgUUID, *msg.MediaID, msg.MessageID, msg.ConversationID, *msg.MediaType)
	if err != nil {
		return nil, fmt.Errorf("downloading media: %w", err)
	}

	switch *msg.MediaType {
	case gm.MediaTypeImageAvif:
		return &Attachment{
			Filename:    "image.avif",
			ContentType: "image/avif",
			Data:        data,
		}, nil

	case gm.MediaTypeAudioOgg:
		return &Attachment{
			Filename:    "audio.ogg",
			ContentType: "audio/ogg",
			Data:        data,
		}, nil

	default:
		return nil, fmt.Errorf("unsupported media type: %s", *msg.MediaType)
	}
}

// resolveMediaUUID finds the UUID required by the Garmin media download API.
func (r *Relay) resolveMediaUUID(ctx context.Context, msg gm.MessageModel) (uuid.UUID, error) {
	if msg.UUID != nil {
		return *msg.UUID, nil
	}
	detail, err := r.api.GetConversationDetail(ctx, msg.ConversationID, gm.WithDetailLimit(100))
	if err != nil {
		return uuid.Nil, fmt.Errorf("lookup failed: %w", err)
	}
	for _, m := range detail.Messages {
		if m.MessageID == msg.MessageID && m.UUID != nil {
			return *m.UUID, nil
		}
	}
	// Fall back to MessageID as UUID (best-effort).
	return msg.MessageID, nil
}

// transcodeImageToAVIF converts image data (JPEG, PNG, etc.) to AVIF using ffmpeg.
// The AVIF muxer requires seekable output, so we write to a temp file.
func transcodeImageToAVIF(ctx context.Context, data []byte) ([]byte, error) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, fmt.Errorf("ffmpeg not found")
	}
	tmp, err := os.CreateTemp("", "garmin-avif-*.avif")
	if err != nil {
		return nil, fmt.Errorf("creating temp file: %w", err)
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath)

	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-i", "pipe:0",
		"-vf", "scale='min(1920,iw)':'min(1920,ih)':force_original_aspect_ratio=decrease:flags=lanczos",
		"-c:v", "libaom-av1",
		"-crf", "30", "-b:v", "0",
		"-cpu-used", "6",
		"-pix_fmt", "yuv444p",
		"-y", tmpPath,
	)
	cmd.Stdin = bytes.NewReader(data)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg avif: %w: %s", err, errBuf.String())
	}
	return os.ReadFile(tmpPath)
}

// transcodeAudioToOGG converts audio data (MP3, M4A, WAV, etc.) to OGG Opus.
// Uses mono 16kbps at 48kHz with a 30-second limit for satellite bandwidth.
func transcodeAudioToOGG(ctx context.Context, data []byte) ([]byte, error) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, fmt.Errorf("ffmpeg not found")
	}
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-i", "pipe:0",
		"-t", "30",
		"-ar", "48000",
		"-ac", "1",
		"-c:a", "libopus",
		"-b:a", "16k",
		"-f", "ogg", "pipe:1",
	)
	cmd.Stdin = bytes.NewReader(data)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg ogg: %w: %s", err, errBuf.String())
	}
	return out.Bytes(), nil
}

// getAudioDurationMs returns the duration of an OGG clip in milliseconds.
// Returns 0 if ffprobe is unavailable or the duration cannot be determined.
func getAudioDurationMs(ctx context.Context, data []byte) (int, error) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		return 0, nil
	}
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		"-f", "ogg", "pipe:0",
	)
	cmd.Stdin = bytes.NewReader(data)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return 0, nil
	}
	var secs float64
	if _, err := fmt.Sscanf(strings.TrimSpace(out.String()), "%f", &secs); err != nil {
		return 0, nil
	}
	return int(secs * 1000), nil
}

// unique returns a deduplicated copy of the slice.
func unique(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func derefFloat64(f *float64) float64 {
	if f == nil {
		return 0
	}
	return *f
}

package main

// Reply buttons with a photo, swipeable product cards and the catalog link card.
//
//   POST /api/send-buttons       also takes media_path (photo on top of the buttons)
//   POST /api/send-carousel      {recipient, body, cards:[{media_path, body, footer?, buttons}]}  -> {success, id}
//   POST /api/send-catalog-link  {recipient, phone, text?, title?, description?, media_path?}     -> {success, id}

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

const (
	minCarouselCards  = 2
	maxCarouselCards  = 10
	maxCardBodyLength = 160
	maxCardButtons    = 3
	cardPhotoSide     = 1080
	cardThumbSide     = 160
	photoTimeout      = 60 * time.Second
)

var catalogPhonePattern = regexp.MustCompile(`^\d{10,15}$`)

type CarouselCard struct {
	MediaPath string        `json:"media_path"`
	Body      string        `json:"body"`
	Footer    string        `json:"footer,omitempty"`
	Buttons   []ReplyButton `json:"buttons"`
}

type CarouselSendRequest struct {
	Recipient string         `json:"recipient"`
	Body      string         `json:"body"`
	Cards     []CarouselCard `json:"cards"`
}

type CatalogLinkRequest struct {
	Recipient   string `json:"recipient"`
	Phone       string `json:"phone"`
	Text        string `json:"text,omitempty"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MediaPath   string `json:"media_path,omitempty"`
}

// quickReplyButtons validates labels and ids and turns them into native-flow buttons.
func quickReplyButtons(in []ReplyButton, limit int) ([]*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton, error) {
	if len(in) < 1 || len(in) > limit {
		return nil, fmt.Errorf("a message needs 1 to %d buttons", limit)
	}
	ids, texts := map[string]bool{}, map[string]bool{}
	out := []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{}
	for i, b := range in {
		text := strings.TrimSpace(b.Text)
		if text == "" || utf8.RuneCountInString(text) > maxReplyButtonLength {
			return nil, fmt.Errorf("button text needs 1 to %d characters", maxReplyButtonLength)
		}
		id := strings.TrimSpace(b.ID)
		if id == "" {
			id = "b" + strconv.Itoa(i+1)
		}
		if ids[id] || texts[text] {
			return nil, fmt.Errorf("duplicate button %q", text)
		}
		ids[id], texts[text] = true, true
		params, _ := json.Marshal(map[string]string{"display_text": text, "id": id})
		out = append(out, &waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
			Name: proto.String("quick_reply"), ButtonParamsJSON: proto.String(string(params)),
		})
	}
	return out, nil
}

func mixedFlowNodes() []waBinary.Node {
	return []waBinary.Node{{
		Tag: "biz",
		Content: []waBinary.Node{{
			Tag:   "interactive",
			Attrs: waBinary.Attrs{"type": "native_flow", "v": "1"},
			Content: []waBinary.Node{{
				Tag: "native_flow", Attrs: waBinary.Attrs{"v": "9", "name": "mixed"},
			}},
		}},
	}}
}

func validateCarousel(req CarouselSendRequest) error {
	body := strings.TrimSpace(req.Body)
	if body == "" || utf8.RuneCountInString(body) > maxButtonsBodyLength {
		return fmt.Errorf("body needs 1 to %d characters", maxButtonsBodyLength)
	}
	if len(req.Cards) < minCarouselCards || len(req.Cards) > maxCarouselCards {
		return fmt.Errorf("a carousel needs %d to %d cards", minCarouselCards, maxCarouselCards)
	}
	ids := map[string]bool{}
	for i, c := range req.Cards {
		if c.MediaPath == "" {
			return fmt.Errorf("card %d needs a photo", i+1)
		}
		text := strings.TrimSpace(c.Body)
		if text == "" || utf8.RuneCountInString(text) > maxCardBodyLength {
			return fmt.Errorf("card %d needs 1 to %d characters", i+1, maxCardBodyLength)
		}
		if len(c.Buttons) != len(req.Cards[0].Buttons) {
			return errors.New("every card needs the same number of buttons")
		}
		if _, err := quickReplyButtons(c.Buttons, maxCardButtons); err != nil {
			return fmt.Errorf("card %d: %w", i+1, err)
		}
		for _, b := range c.Buttons {
			if strings.TrimSpace(b.ID) == "" || ids[b.ID] {
				return fmt.Errorf("card %d: every button needs its own id", i+1)
			}
			ids[b.ID] = true
		}
	}
	return nil
}

// interactiveCard never sets an empty title or subtitle: the iPhone drops the whole message.
func interactiveCard(body, footer string, photo *waE2E.ImageMessage, buttons []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton) *waE2E.InteractiveMessage {
	card := &waE2E.InteractiveMessage{
		Body: &waE2E.InteractiveMessage_Body{Text: proto.String(strings.TrimSpace(body))},
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
			Buttons: buttons, MessageParamsJSON: proto.String("{}"), MessageVersion: proto.Int32(1),
		}},
	}
	if footer = strings.TrimSpace(footer); footer != "" {
		card.Footer = &waE2E.InteractiveMessage_Footer{Text: proto.String(footer)}
	}
	if photo != nil {
		card.Header = &waE2E.InteractiveMessage_Header{
			HasMediaAttachment: proto.Bool(true),
			Media:              &waE2E.InteractiveMessage_Header_ImageMessage{ImageMessage: photo},
		}
	}
	return card
}

func buildCarousel(req CarouselSendRequest, photos []*waE2E.ImageMessage) (*waE2E.Message, error) {
	if err := validateCarousel(req); err != nil {
		return nil, err
	}
	cards := []*waE2E.InteractiveMessage{}
	for i, c := range req.Cards {
		buttons, err := quickReplyButtons(c.Buttons, maxCardButtons)
		if err != nil {
			return nil, err
		}
		cards = append(cards, interactiveCard(c.Body, c.Footer, photos[i], buttons))
	}
	return &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
		Body: &waE2E.InteractiveMessage_Body{Text: proto.String(strings.TrimSpace(req.Body))},
		InteractiveMessage: &waE2E.InteractiveMessage_CarouselMessage_{CarouselMessage: &waE2E.InteractiveMessage_CarouselMessage{
			Cards: cards, MessageVersion: proto.Int32(1),
		}},
	}}, nil
}

func describeCarousel(req CarouselSendRequest) string {
	lines := []string{strings.TrimSpace(req.Body)}
	for _, c := range req.Cards {
		labels := []string{}
		for _, b := range c.Buttons {
			labels = append(labels, "["+strings.TrimSpace(b.Text)+"]")
		}
		lines = append(lines, "- "+strings.ReplaceAll(strings.TrimSpace(c.Body), "\n", " ")+" "+strings.Join(labels, " "))
	}
	return strings.Join(lines, "\n")
}

func buildCatalogLink(req CatalogLinkRequest, thumb []byte) (*waE2E.Message, string, error) {
	if !catalogPhonePattern.MatchString(req.Phone) {
		return nil, "", errors.New("phone needs 10 to 15 digits with the country code")
	}
	link := "https://wa.me/c/" + req.Phone
	text := link
	if t := strings.TrimSpace(req.Text); t != "" {
		text = t + "\n" + link
	}
	msg := &waE2E.ExtendedTextMessage{Text: proto.String(text), MatchedText: proto.String(link)}
	if t := strings.TrimSpace(req.Title); t != "" {
		msg.Title = proto.String(t)
	}
	if d := strings.TrimSpace(req.Description); d != "" {
		msg.Description = proto.String(d)
	}
	if len(thumb) > 0 {
		msg.JPEGThumbnail = thumb
	}
	return &waE2E.Message{ExtendedTextMessage: msg}, text, nil
}

func jpegOf(ctx context.Context, path string, side int) ([]byte, error) {
	dir, err := os.MkdirTemp("", "card")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	out := filepath.Join(dir, "photo.jpg")
	scale := fmt.Sprintf("scale='min(%d,iw)':'min(%d,ih)':force_original_aspect_ratio=decrease", side, side)
	if msg, err := exec.CommandContext(ctx, "ffmpeg", "-y", "-loglevel", "error", "-i", path, "-frames:v", "1", "-vf", scale, "-q:v", "4", out).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ffmpeg failed: %v: %s", err, strings.TrimSpace(string(msg)))
	}
	return os.ReadFile(out)
}

func uploadCardPhoto(client *whatsmeow.Client, path string) (*waE2E.ImageMessage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), photoTimeout)
	defer cancel()
	data, err := jpegOf(ctx, path, cardPhotoSide)
	if err != nil {
		return nil, err
	}
	thumb, err := jpegOf(ctx, path, cardThumbSide)
	if err != nil {
		return nil, err
	}
	up, err := client.Upload(ctx, data, whatsmeow.MediaImage)
	if err != nil {
		return nil, fmt.Errorf("upload failed: %v", err)
	}
	return &waE2E.ImageMessage{
		URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath), MediaKey: up.MediaKey,
		Mimetype: proto.String("image/jpeg"), FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256,
		FileLength: proto.Uint64(up.FileLength), JPEGThumbnail: thumb, MediaKeyTimestamp: proto.Int64(time.Now().Unix()),
	}, nil
}

func registerInteractiveCardEndpoints(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client, store *MessageStore, allowedMediaRoots []string) {
	fail := func(w http.ResponseWriter, code int, err error) {
		writeJSON(w, code, richSendResult{Message: err.Error()})
	}

	mux.HandleFunc("/api/send-buttons", auth(func(w http.ResponseWriter, r *http.Request) {
		var req ButtonsSendRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		msg, nodes, err := buildReplyButtons(req)
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if req.MediaPath != "" {
			path, err := validateMediaPath(req.MediaPath, allowedMediaRoots)
			if err != nil {
				fail(w, http.StatusBadRequest, err)
				return
			}
			photo, err := uploadCardPhoto(client, path)
			if err != nil {
				fail(w, http.StatusBadGateway, err)
				return
			}
			msg.InteractiveMessage.Header = interactiveCard("", "", photo, nil).Header
		}
		sent, err := sendRichMessage(client, store, req.Recipient, msg, describeButtons(req), "interactive",
			whatsmeow.SendRequestExtra{AdditionalNodes: &nodes})
		writeRich(w, sent, err, "buttons")
	}))

	mux.HandleFunc("/api/send-carousel", auth(func(w http.ResponseWriter, r *http.Request) {
		var req CarouselSendRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		if err := validateCarousel(req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		photos := []*waE2E.ImageMessage{}
		for _, c := range req.Cards {
			path, err := validateMediaPath(c.MediaPath, allowedMediaRoots)
			if err != nil {
				fail(w, http.StatusBadRequest, err)
				return
			}
			photo, err := uploadCardPhoto(client, path)
			if err != nil {
				fail(w, http.StatusBadGateway, err)
				return
			}
			photos = append(photos, photo)
		}
		msg, err := buildCarousel(req, photos)
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		nodes := mixedFlowNodes()
		sent, err := sendRichMessage(client, store, req.Recipient, msg, describeCarousel(req), "interactive",
			whatsmeow.SendRequestExtra{AdditionalNodes: &nodes})
		writeRich(w, sent, err, "carousel")
	}))

	mux.HandleFunc("/api/send-catalog-link", auth(func(w http.ResponseWriter, r *http.Request) {
		var req CatalogLinkRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		var thumb []byte
		if req.MediaPath != "" {
			path, err := validateMediaPath(req.MediaPath, allowedMediaRoots)
			if err == nil {
				thumb, err = jpegOf(r.Context(), path, cardThumbSide)
			}
			if err != nil {
				fail(w, http.StatusBadRequest, err)
				return
			}
		}
		msg, text, err := buildCatalogLink(req, thumb)
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		sent, err := sendRichMessage(client, store, req.Recipient, msg, text, "")
		writeRich(w, sent, err, "catalog link")
	}))
}

package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emilhauk/msg/internal/model"
	redisclient "github.com/emilhauk/msg/internal/redis"
)

const (
	maxWebhookBodyBytes  = 64 << 10
	maxWebhookTextRunes  = 4000
	maxWebhookNameRunes  = 50
	maxWebhookIDAttempts = 1000
)

func (h *MessagesHandler) HandleWebhook(w http.ResponseWriter, r *http.Request) {
	roomID, author, err := h.Redis.GetWebhookTarget(r.Context(), r.PathValue("token"))
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if author == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxWebhookBodyBytes)
	var text string
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType == "application/json" {
		var body struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		text = body.Text
	} else {
		text = r.PostFormValue("text")
	}
	text = strings.TrimSpace(text)
	if text == "" || utf8.RuneCountInString(text) > maxWebhookTextRunes {
		http.Error(w, fmt.Sprintf("text must be 1–%d characters", maxWebhookTextRunes), http.StatusBadRequest)
		return
	}

	now := time.Now()
	var msgID string
	for attempt := 0; ; attempt++ {
		msgID = fmt.Sprintf("%d-%s", now.UnixMilli(), author.ID)
		reserved, err := h.Redis.ReserveMessageID(r.Context(), msgID)
		if err != nil || attempt == maxWebhookIDAttempts {
			http.Error(w, "failed to save message", http.StatusInternalServerError)
			return
		}
		if reserved {
			break
		}
		now = now.Add(time.Millisecond)
	}
	msg := model.Message{
		ID:          msgID,
		RoomID:      roomID,
		UserID:      author.ID,
		Text:        text,
		CreatedAt:   now,
		CreatedAtMS: strconv.FormatInt(now.UnixMilli(), 10),
		User:        author,
	}
	if err := h.saveAndBroadcast(r.Context(), &msg); err != nil {
		http.Error(w, "failed to save message", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *RoomsHandler) HandleCreateWebhook(w http.ResponseWriter, r *http.Request) {
	room, user := h.roomForMember(w, r)
	if room == nil {
		return
	}

	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" || utf8.RuneCountInString(name) > maxWebhookNameRunes {
		http.Error(w, fmt.Sprintf("name must be 1–%d characters", maxWebhookNameRunes), http.StatusBadRequest)
		return
	}

	token, err := h.Redis.CreateWebhook(r.Context(), room.ID, name, user.ID)
	if errors.Is(err, redisclient.ErrTooManyWebhooks) {
		http.Error(w, fmt.Sprintf("a room can have at most %d webhooks", redisclient.MaxWebhooksPerRoom), http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, "failed to create webhook", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	h.renderPanel(w, r, room, user, h.BaseURL+"/hooks/"+token)
}

func (h *RoomsHandler) HandleDeleteWebhook(w http.ResponseWriter, r *http.Request) {
	room, user := h.roomForMember(w, r)
	if room == nil {
		return
	}

	found, err := h.Redis.DeleteWebhook(r.Context(), room.ID, r.PathValue("webhookID"))
	if err != nil {
		http.Error(w, "failed to delete webhook", http.StatusInternalServerError)
		return
	}
	if !found {
		http.Error(w, "webhook not found", http.StatusNotFound)
		return
	}
	h.renderPanel(w, r, room, user, "")
}

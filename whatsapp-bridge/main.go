package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/mdp/qrterminal"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// Global variables for QR code state management
var (
	currentQRCode   string
	isAuthenticated bool
	authMutex       sync.RWMutex
	lastQRUpdate    time.Time
)

// Message represents a chat message for our client
type Message struct {
	Time      time.Time
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
	Filename  string
}

// Database handler for storing message history
type MessageStore struct {
	db *sql.DB
}

// Initialize message store
func NewMessageStore() (*MessageStore, error) {
	// Create directory for database if it doesn't exist
	if err := os.MkdirAll("store", 0755); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}

	// Open SQLite database for messages
	db, err := sql.Open("sqlite3", "file:store/messages.db?_foreign_keys=on")
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %v", err)
	}

	// Create tables if they don't exist
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			last_message_time TIMESTAMP
		);

		CREATE TABLE IF NOT EXISTS messages (
			id TEXT,
			chat_jid TEXT,
			sender TEXT,
			content TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			media_type TEXT,
			filename TEXT,
			url TEXT,
			media_key BLOB,
			file_sha256 BLOB,
			file_enc_sha256 BLOB,
			file_length INTEGER,
			reply_to_id TEXT,
			reply_to_sender TEXT,
			reply_to_content TEXT,
			PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);

		CREATE TABLE IF NOT EXISTS scheduled_messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			recipient TEXT NOT NULL,
			message TEXT,
			media_path TEXT,
			scheduled_time TIMESTAMP NOT NULL,
			status TEXT DEFAULT 'pending',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			sent_at TIMESTAMP,
			error TEXT
		);

		CREATE TABLE IF NOT EXISTS watched_channels (
			jid TEXT PRIMARY KEY,
			name TEXT,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		);

		-- Poll votes waiting for the webhook (unix seconds): kept until delivered.
		CREATE TABLE IF NOT EXISTS webhook_outbox (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			payload TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			attempts INTEGER NOT NULL DEFAULT 0,
			next_try_at INTEGER NOT NULL,
			delivered_at INTEGER
		);
	`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create tables: %v", err)
	}

	// Run migrations for existing databases
	store := &MessageStore{db: db}
	store.runMigrations()

	return store, nil
}

// Run database migrations for schema updates
func (store *MessageStore) runMigrations() {
	// Add reply columns if they don't exist
	columns := []string{"reply_to_id", "reply_to_sender", "reply_to_content"}
	for _, col := range columns {
		// Check if column exists
		var count int
		err := store.db.QueryRow(
			"SELECT COUNT(*) FROM pragma_table_info('messages') WHERE name = ?", col,
		).Scan(&count)
		if err != nil || count == 0 {
			// Column doesn't exist, add it
			_, err = store.db.Exec(fmt.Sprintf("ALTER TABLE messages ADD COLUMN %s TEXT", col))
			if err != nil {
				fmt.Printf("Warning: Could not add column %s: %v\n", col, err)
			} else {
				fmt.Printf("Added column %s to messages table\n", col)
			}
		}
	}

	// Add archived column to chats table if it doesn't exist
	var archivedColCount int
	err := store.db.QueryRow(
		"SELECT COUNT(*) FROM pragma_table_info('chats') WHERE name = 'archived'",
	).Scan(&archivedColCount)
	if err != nil || archivedColCount == 0 {
		// Column doesn't exist, add it with default value of 0 (not archived)
		_, err = store.db.Exec("ALTER TABLE chats ADD COLUMN archived BOOLEAN DEFAULT 0")
		if err != nil {
			fmt.Printf("Warning: Could not add column archived to chats: %v\n", err)
		} else {
			fmt.Printf("Added column archived to chats table\n")
		}
	}
}

// migrateLIDChats moves messages stored under LID JIDs to their phone-number JID equivalents.
// This is a one-time migration for data stored before LID resolution was added.
func (store *MessageStore) migrateLIDChats(client *whatsmeow.Client, logger waLog.Logger) {
	// Find all LID-based chats
	rows, err := store.db.Query("SELECT jid FROM chats WHERE jid LIKE '%@lid'")
	if err != nil {
		logger.Warnf("LID migration: failed to query LID chats: %v", err)
		return
	}
	defer rows.Close()

	var lidJIDs []string
	for rows.Next() {
		var jid string
		if err := rows.Scan(&jid); err == nil {
			lidJIDs = append(lidJIDs, jid)
		}
	}

	if len(lidJIDs) == 0 {
		return
	}

	logger.Infof("LID migration: found %d LID-based chats to migrate", len(lidJIDs))

	for _, lidJIDStr := range lidJIDs {
		lidJID, err := types.ParseJID(lidJIDStr)
		if err != nil {
			logger.Warnf("LID migration: failed to parse JID %s: %v", lidJIDStr, err)
			continue
		}

		pnJID, err := client.Store.LIDs.GetPNForLID(context.Background(), lidJID)
		if err != nil || pnJID.IsEmpty() {
			logger.Warnf("LID migration: no phone mapping for LID %s: %v", lidJIDStr, err)
			continue
		}

		phoneJIDStr := pnJID.String()
		logger.Infof("LID migration: migrating %s → %s", lidJIDStr, phoneJIDStr)

		// Ensure the phone-number chat exists
		var phoneExists int
		store.db.QueryRow("SELECT COUNT(*) FROM chats WHERE jid = ?", phoneJIDStr).Scan(&phoneExists)
		if phoneExists == 0 {
			// Copy the LID chat as the phone chat
			_, err = store.db.Exec(
				"INSERT INTO chats (jid, name, last_message_time, archived) SELECT ?, name, last_message_time, archived FROM chats WHERE jid = ?",
				phoneJIDStr, lidJIDStr,
			)
			if err != nil {
				logger.Warnf("LID migration: failed to create phone chat %s: %v", phoneJIDStr, err)
				continue
			}
		}

		// Reassign messages from LID chat to phone chat.
		// Use INSERT OR IGNORE to skip duplicates (same message ID in both chats).
		_, err = store.db.Exec(`
			INSERT OR IGNORE INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length, reply_to_id, reply_to_sender, reply_to_content)
			SELECT id, ?, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length, reply_to_id, reply_to_sender, reply_to_content
			FROM messages WHERE chat_jid = ?
		`, phoneJIDStr, lidJIDStr)
		if err != nil {
			logger.Warnf("LID migration: failed to migrate messages from %s to %s: %v", lidJIDStr, phoneJIDStr, err)
			continue
		}

		// Also update sender fields that contain LID user IDs
		_, err = store.db.Exec(
			"UPDATE messages SET sender = ? WHERE chat_jid = ? AND sender = ?",
			pnJID.User, phoneJIDStr, lidJID.User,
		)
		if err != nil {
			logger.Warnf("LID migration: failed to update senders in %s: %v", phoneJIDStr, err)
		}

		// Update last_message_time on the phone chat to the most recent message
		store.db.Exec(`
			UPDATE chats SET last_message_time = (
				SELECT MAX(timestamp) FROM messages WHERE chat_jid = ?
			) WHERE jid = ?
		`, phoneJIDStr, phoneJIDStr)

		// Delete old LID messages and chat
		store.db.Exec("DELETE FROM messages WHERE chat_jid = ?", lidJIDStr)
		store.db.Exec("DELETE FROM chats WHERE jid = ?", lidJIDStr)

		logger.Infof("LID migration: successfully migrated %s → %s", lidJIDStr, phoneJIDStr)
	}

	logger.Infof("LID migration: complete")
}

// Close the database connection
func (store *MessageStore) Close() error {
	return store.db.Close()
}

// Store a chat in the database
func (store *MessageStore) StoreChat(jid, name string, lastMessageTime time.Time) error {
	_, err := store.db.Exec(
		"INSERT OR REPLACE INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
		jid, name, lastMessageTime,
	)
	return err
}

// SetChatArchived updates the archived status of a chat
func (store *MessageStore) SetChatArchived(jid string, archived bool) error {
	_, err := store.db.Exec(
		"UPDATE chats SET archived = ? WHERE jid = ?",
		archived, jid,
	)
	return err
}

// Store a message in the database
func (store *MessageStore) StoreMessage(id, chatJID, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64,
	replyToID, replyToSender, replyToContent string) error {
	// Only store if there's actual content or media
	if content == "" && mediaType == "" {
		return nil
	}

	_, err := store.db.Exec(
		`INSERT OR REPLACE INTO messages
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length, reply_to_id, reply_to_sender, reply_to_content)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, replyToID, replyToSender, replyToContent,
	)
	return err
}

// Get messages from a chat
func (store *MessageStore) GetMessages(chatJID string, limit int) ([]Message, error) {
	rows, err := store.db.Query(
		"SELECT sender, content, timestamp, is_from_me, media_type, filename FROM messages WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?",
		chatJID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var msg Message
		var timestamp time.Time
		err := rows.Scan(&msg.Sender, &msg.Content, &timestamp, &msg.IsFromMe, &msg.MediaType, &msg.Filename)
		if err != nil {
			return nil, err
		}
		msg.Time = timestamp
		messages = append(messages, msg)
	}

	return messages, nil
}

// Get all chats
func (store *MessageStore) GetChats() (map[string]time.Time, error) {
	rows, err := store.db.Query("SELECT jid, last_message_time FROM chats ORDER BY last_message_time DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := make(map[string]time.Time)
	for rows.Next() {
		var jid string
		var lastMessageTime time.Time
		err := rows.Scan(&jid, &lastMessageTime)
		if err != nil {
			return nil, err
		}
		chats[jid] = lastMessageTime
	}

	return chats, nil
}

// Extract text content from a message
func extractTextContent(msg *waProto.Message) string {
	if msg == nil {
		return ""
	}

	// Try to get text content
	if text := msg.GetConversation(); text != "" {
		return text
	} else if extendedText := msg.GetExtendedTextMessage(); extendedText != nil {
		return extendedText.GetText()
	}

	// Extract caption from media messages
	if img := msg.GetImageMessage(); img != nil {
		return img.GetCaption()
	}
	if vid := msg.GetVideoMessage(); vid != nil {
		return vid.GetCaption()
	}
	if doc := msg.GetDocumentMessage(); doc != nil {
		return doc.GetCaption()
	}

	return ""
}

// SendMessageResponse represents the response for the send message API
type SendMessageResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// SendPollRequest represents the request body for the send poll API
type SendPollRequest struct {
	Recipient       string   `json:"recipient"`
	Name            string   `json:"name"`
	Options         []string `json:"options"`
	SelectableCount int      `json:"selectable_count"` // 0 = any number of options
}

// SendPollResponse is SendMessageResponse plus the poll's message id, which
// votes name as poll_id.
type SendPollResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	ID      string `json:"id,omitempty"`
}

// SendMessageRequest represents the request body for the send message API
type SendMessageRequest struct {
	Recipient  string `json:"recipient"`
	Message    string `json:"message"`
	MediaPath  string `json:"media_path,omitempty"` // Local file path (Go bridge will read it)
	MediaURL   string `json:"media_url,omitempty"`  // Remote URL to download and send
	MediaData  string `json:"media_data,omitempty"` // Base64-encoded file data
	Filename   string `json:"filename,omitempty"`   // Original filename (for media_data or media_url)
	ReplyToID  string `json:"reply_to_id,omitempty"`
	ReplyToJID string `json:"reply_to_jid,omitempty"` // JID of the sender of the message being replied to
}

// ScheduledMessage represents a message scheduled for future delivery
type ScheduledMessage struct {
	ID            int64     `json:"id"`
	Recipient     string    `json:"recipient"`
	Message       string    `json:"message"`
	MediaPath     string    `json:"media_path,omitempty"`
	ScheduledTime time.Time `json:"scheduled_time"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"created_at"`
	SentAt        time.Time `json:"sent_at,omitempty"`
	Error         string    `json:"error,omitempty"`
}

// ScheduleMessageRequest represents the request body for scheduling a message
type ScheduleMessageRequest struct {
	Recipient     string `json:"recipient"`
	Message       string `json:"message"`
	MediaPath     string `json:"media_path,omitempty"`
	ScheduledTime string `json:"scheduled_time"` // ISO 8601 format
}

// ScheduleMessageResponse represents the response for the schedule message API
type ScheduleMessageResponse struct {
	Success bool              `json:"success"`
	Message string            `json:"message"`
	ID      int64             `json:"id,omitempty"`
	Data    *ScheduledMessage `json:"data,omitempty"`
}

// Store a scheduled message
func (store *MessageStore) StoreScheduledMessage(recipient, message, mediaPath string, scheduledTime time.Time) (int64, error) {
	result, err := store.db.Exec(
		"INSERT INTO scheduled_messages (recipient, message, media_path, scheduled_time) VALUES (?, ?, ?, ?)",
		recipient, message, mediaPath, scheduledTime,
	)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

// Get a scheduled message by ID
func (store *MessageStore) GetScheduledMessage(id int64) (*ScheduledMessage, error) {
	var msg ScheduledMessage
	var sentAt sql.NullTime
	var errorMsg sql.NullString

	err := store.db.QueryRow(
		"SELECT id, recipient, message, media_path, scheduled_time, status, created_at, sent_at, error FROM scheduled_messages WHERE id = ?",
		id,
	).Scan(&msg.ID, &msg.Recipient, &msg.Message, &msg.MediaPath, &msg.ScheduledTime, &msg.Status, &msg.CreatedAt, &sentAt, &errorMsg)

	if err != nil {
		return nil, err
	}

	if sentAt.Valid {
		msg.SentAt = sentAt.Time
	}
	if errorMsg.Valid {
		msg.Error = errorMsg.String
	}

	return &msg, nil
}

// Get all scheduled messages with optional status filter
func (store *MessageStore) GetScheduledMessages(status string) ([]ScheduledMessage, error) {
	var rows *sql.Rows
	var err error

	if status != "" {
		rows, err = store.db.Query(
			"SELECT id, recipient, message, media_path, scheduled_time, status, created_at, sent_at, error FROM scheduled_messages WHERE status = ? ORDER BY scheduled_time ASC",
			status,
		)
	} else {
		rows, err = store.db.Query(
			"SELECT id, recipient, message, media_path, scheduled_time, status, created_at, sent_at, error FROM scheduled_messages ORDER BY scheduled_time ASC",
		)
	}

	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []ScheduledMessage
	for rows.Next() {
		var msg ScheduledMessage
		var sentAt sql.NullTime
		var errorMsg sql.NullString

		err := rows.Scan(&msg.ID, &msg.Recipient, &msg.Message, &msg.MediaPath, &msg.ScheduledTime, &msg.Status, &msg.CreatedAt, &sentAt, &errorMsg)
		if err != nil {
			return nil, err
		}

		if sentAt.Valid {
			msg.SentAt = sentAt.Time
		}
		if errorMsg.Valid {
			msg.Error = errorMsg.String
		}

		messages = append(messages, msg)
	}

	return messages, nil
}

// Get due scheduled messages (pending and scheduled_time <= now)
func (store *MessageStore) GetDueScheduledMessages() ([]ScheduledMessage, error) {
	rows, err := store.db.Query(
		"SELECT id, recipient, message, media_path, scheduled_time, status, created_at FROM scheduled_messages WHERE status = 'pending' AND scheduled_time <= datetime('now') ORDER BY scheduled_time ASC",
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []ScheduledMessage
	for rows.Next() {
		var msg ScheduledMessage
		err := rows.Scan(&msg.ID, &msg.Recipient, &msg.Message, &msg.MediaPath, &msg.ScheduledTime, &msg.Status, &msg.CreatedAt)
		if err != nil {
			return nil, err
		}
		messages = append(messages, msg)
	}

	return messages, nil
}

// Update scheduled message status
func (store *MessageStore) UpdateScheduledMessageStatus(id int64, status string, errorMsg string) error {
	if status == "sent" {
		_, err := store.db.Exec(
			"UPDATE scheduled_messages SET status = ?, sent_at = datetime('now'), error = ? WHERE id = ?",
			status, errorMsg, id,
		)
		return err
	}
	_, err := store.db.Exec(
		"UPDATE scheduled_messages SET status = ?, error = ? WHERE id = ?",
		status, errorMsg, id,
	)
	return err
}

// Delete a scheduled message
func (store *MessageStore) DeleteScheduledMessage(id int64) error {
	result, err := store.db.Exec("DELETE FROM scheduled_messages WHERE id = ? AND status = 'pending'", id)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return fmt.Errorf("scheduled message not found or already processed")
	}
	return nil
}

// WatchedChannel represents a channel being monitored for messages
type WatchedChannel struct {
	JID       string    `json:"jid"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

// WebhookPayload represents the payload sent to external webhooks
type WebhookPayload struct {
	Event     string    `json:"event"`
	Timestamp time.Time `json:"timestamp"`
	Chat      struct {
		JID  string `json:"jid"`
		Name string `json:"name"`
	} `json:"chat"`
	Message struct {
		ID        string    `json:"id"`
		Sender    string    `json:"sender"`
		Content   string    `json:"content"`
		IsFromMe  bool      `json:"is_from_me"`
		MediaType string    `json:"media_type,omitempty"`
		Filename  string    `json:"filename,omitempty"`
		PollVote  *PollVote `json:"poll_vote,omitempty"`
	} `json:"message"`
}

// PollVote is a decrypted vote on a poll this bridge sent: the poll's message id
// and the hex SHA-256 of each option now ticked (the full selection, so an empty
// list means every option was unticked). SenderTimestampMS is when the voter's
// phone made the vote, in milliseconds (omitted when the phone sent none): the
// message time has whole seconds only, so quick ticks share it.
type PollVote struct {
	PollID            string   `json:"poll_id"`
	Selected          []string `json:"selected"`
	SenderTimestampMS int64    `json:"sender_timestamp_ms,omitempty"`
}

func pollVoteFrom(update *waProto.PollUpdateMessage, selected []string) PollVote {
	return PollVote{PollID: update.GetPollCreationMessageKey().GetID(), Selected: selected, SenderTimestampMS: update.GetSenderTimestampMS()}
}

// Add a channel to the watch list
func (store *MessageStore) AddWatchedChannel(jid, name string) error {
	_, err := store.db.Exec(
		"INSERT OR REPLACE INTO watched_channels (jid, name, created_at) VALUES (?, ?, datetime('now'))",
		jid, name,
	)
	return err
}

// Remove a channel from the watch list
func (store *MessageStore) RemoveWatchedChannel(jid string) error {
	result, err := store.db.Exec("DELETE FROM watched_channels WHERE jid = ?", jid)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return fmt.Errorf("channel not found in watch list")
	}
	return nil
}

// Get all watched channels
func (store *MessageStore) GetWatchedChannels() ([]WatchedChannel, error) {
	rows, err := store.db.Query("SELECT jid, name, created_at FROM watched_channels ORDER BY created_at DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var channels []WatchedChannel
	for rows.Next() {
		var ch WatchedChannel
		err := rows.Scan(&ch.JID, &ch.Name, &ch.CreatedAt)
		if err != nil {
			return nil, err
		}
		channels = append(channels, ch)
	}
	return channels, nil
}

// Check if a channel is being watched
func (store *MessageStore) IsChannelWatched(jid string) bool {
	var count int
	err := store.db.QueryRow("SELECT COUNT(*) FROM watched_channels WHERE jid = ?", jid).Scan(&count)
	if err != nil {
		return false
	}
	return count > 0
}

// Get webhook URL from environment
func getWebhookURL() string {
	return os.Getenv("WHATSAPP_WEBHOOK_URL")
}

// Get public base URL for external access. Set WHATSAPP_PUBLIC_URL to the
// address other machines use to reach this bridge (e.g. http://192.0.2.10:8080
// or https://whatsapp.example.com). Falls back to localhost:8080 only if unset.
func getPublicBaseURL() string {
	url := os.Getenv("WHATSAPP_PUBLIC_URL")
	if url == "" {
		return "http://localhost:8080"
	}
	// Remove trailing slash if present
	return strings.TrimSuffix(url, "/")
}

// shouldForward reports whether a chat's messages go to the webhook: direct
// chats (phone JID or unresolved @lid) always, other chats only when watched.
func shouldForward(chatJID string, watched bool) bool {
	return strings.HasSuffix(chatJID, "@s.whatsapp.net") || strings.HasSuffix(chatJID, "@lid") || watched
}

// MessagesAfter returns stored messages newer than after, oldest first, for
// chats that shouldForward accepts, as webhook payloads (catch-up for a
// consumer that missed live webhooks).
func (store *MessageStore) MessagesAfter(after time.Time, limit int) ([]WebhookPayload, error) {
	rows, err := store.db.Query(
		`SELECT m.id, m.chat_jid, COALESCE(c.name, ''), COALESCE(m.sender, ''), COALESCE(m.content, ''),
			m.timestamp, m.is_from_me, COALESCE(m.media_type, ''), COALESCE(m.filename, '')
		FROM messages m LEFT JOIN chats c ON c.jid = m.chat_jid
		WHERE julianday(m.timestamp) > julianday(?) ORDER BY julianday(m.timestamp), m.id`,
		after,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	payloads := []WebhookPayload{}
	for rows.Next() && len(payloads) < limit {
		var p WebhookPayload
		if err := rows.Scan(&p.Message.ID, &p.Chat.JID, &p.Chat.Name, &p.Message.Sender, &p.Message.Content,
			&p.Timestamp, &p.Message.IsFromMe, &p.Message.MediaType, &p.Message.Filename); err != nil {
			return nil, err
		}
		if !shouldForward(p.Chat.JID, store.IsChannelWatched(p.Chat.JID)) {
			continue
		}
		p.Event = "message"
		payloads = append(payloads, p)
	}
	return payloads, rows.Err()
}

// Send webhook notification for a watched channel message. timestamp is when the
// message was sent (msg.Info.Timestamp), not when it is forwarded.
func sendWebhookNotification(chatJID, chatName, messageID, sender, content string, isFromMe bool, mediaType, filename string, timestamp time.Time, logger waLog.Logger) {
	webhookURL := getWebhookURL()
	if webhookURL == "" {
		return
	}

	payload := WebhookPayload{
		Event:     "message",
		Timestamp: timestamp,
	}
	payload.Chat.JID = chatJID
	payload.Chat.Name = chatName
	payload.Message.ID = messageID
	payload.Message.Sender = sender
	payload.Message.Content = content
	payload.Message.IsFromMe = isFromMe
	payload.Message.MediaType = mediaType
	payload.Message.Filename = filename
	postWebhook(webhookURL, payload, chatJID, logger)
}

// Send webhook notification for a poll vote, like sendWebhookNotification with
// an empty content. The vote is stored in the outbox first and delivered from
// there, so a webhook that is down gets it later (a vote cannot be fetched again).
func sendPollVoteWebhook(store *MessageStore, chatJID, chatName, messageID, sender string, isFromMe bool, vote PollVote, timestamp time.Time, logger waLog.Logger) {
	webhookURL := getWebhookURL()
	if webhookURL == "" {
		return
	}

	payload := WebhookPayload{
		Event:     "message",
		Timestamp: timestamp,
	}
	payload.Chat.JID = chatJID
	payload.Chat.Name = chatName
	payload.Message.ID = messageID
	payload.Message.Sender = sender
	payload.Message.IsFromMe = isFromMe
	payload.Message.PollVote = &vote
	if err := store.EnqueueWebhook(payload); err != nil {
		logger.Warnf("Failed to store poll vote %s for the webhook: %v", messageID, err)
		return
	}
	outboxRuns.Add(1)
	go func() {
		defer outboxRuns.Done()
		deliverWebhooks(store, logger)
	}()
}

// outboxRuns counts the deliveries started for a new vote (tests wait for them).
var outboxRuns sync.WaitGroup

// webhookNow is the outbox clock (tests replace it).
var webhookNow = time.Now

// webhookClient posts every webhook; the timeout keeps a hung receiver from
// holding a delivery forever. Redirects are not followed: a POST would be
// re-sent as a GET (and the secret header passed on), so a 3xx counts as a failure.
var webhookClient = &http.Client{
	Timeout:       15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// outboxMu lets one outbox delivery run at a time, so a vote is never posted twice at once.
var outboxMu sync.Mutex

// Delivered outbox rows are kept this long (seconds), then deleted.
const outboxKeep = 14 * 24 * 60 * 60

// newWebhookRequest builds a webhook POST; with WHATSAPP_WEBHOOK_SECRET set it
// carries that value in X-Webhook-Secret so the receiver can check the sender.
func newWebhookRequest(webhookURL string, body []byte) (*http.Request, error) {
	req, err := http.NewRequest(http.MethodPost, webhookURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if secret := os.Getenv("WHATSAPP_WEBHOOK_SECRET"); secret != "" {
		req.Header.Set("X-Webhook-Secret", secret)
	}
	return req, nil
}

// EnqueueWebhook stores a payload in the outbox, due at once.
func (store *MessageStore) EnqueueWebhook(payload WebhookPayload) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	now := webhookNow().Unix()
	_, err = store.db.Exec("INSERT INTO webhook_outbox (payload, created_at, next_try_at) VALUES (?, ?, ?)", string(body), now, now)
	return err
}

// outboxBackoff is the wait after a failed delivery: 1, 5, 15 minutes, then hourly.
func outboxBackoff(attempts int) time.Duration {
	steps := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}
	if attempts >= 1 && attempts <= len(steps) {
		return steps[attempts-1]
	}
	return time.Hour
}

// deliverWebhooks posts the due outbox rows oldest first. A 2xx marks a row
// delivered; a refusal (any other answer) sets that row's next try and the pass
// goes on, so one refused vote never holds back the others. A receiver that does
// not answer at all ends the pass (the rest would fail the same way). Order is not
// needed: each vote carries its poll's full selection and the time it was cast, and
// the receiver ignores a vote older than one it has applied. Delivered rows older
// than outboxKeep are deleted.
func deliverWebhooks(store *MessageStore, logger waLog.Logger) {
	if !outboxMu.TryLock() {
		return
	}
	defer outboxMu.Unlock()
	webhookURL := getWebhookURL()
	if webhookURL == "" {
		return
	}
	now := webhookNow().Unix()
	if _, err := store.db.Exec("DELETE FROM webhook_outbox WHERE delivered_at IS NOT NULL AND delivered_at < ?", now-outboxKeep); err != nil {
		logger.Warnf("Failed to prune the webhook outbox: %v", err)
	}

	type due struct {
		seq      int64
		payload  string
		attempts int
	}
	rows, err := store.db.Query("SELECT seq, payload, attempts FROM webhook_outbox WHERE delivered_at IS NULL AND next_try_at <= ? ORDER BY seq LIMIT 50", now)
	if err != nil {
		logger.Warnf("Failed to read the webhook outbox: %v", err)
		return
	}
	var list []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.seq, &d.payload, &d.attempts); err != nil {
			rows.Close()
			logger.Warnf("Failed to read the webhook outbox: %v", err)
			return
		}
		list = append(list, d)
	}
	rows.Close()

	for _, d := range list {
		ok, answered, reason := postOutboxRow(webhookURL, []byte(d.payload))
		if ok {
			if _, err := store.db.Exec("UPDATE webhook_outbox SET delivered_at = ? WHERE seq = ?", webhookNow().Unix(), d.seq); err != nil {
				logger.Warnf("Failed to mark webhook %d delivered: %v", d.seq, err)
				return
			}
			continue
		}
		attempts := d.attempts + 1
		next := webhookNow().Add(outboxBackoff(attempts)).Unix()
		if _, err := store.db.Exec("UPDATE webhook_outbox SET attempts = ?, next_try_at = ? WHERE seq = ?", attempts, next, d.seq); err != nil {
			logger.Warnf("Failed to reschedule webhook %d: %v", d.seq, err)
		}
		logger.Warnf("Webhook %d not delivered (attempt %d): %s; next try in %s", d.seq, attempts, reason, outboxBackoff(attempts))
		if !answered {
			return
		}
	}
}

// postOutboxRow posts one stored payload: ok when accepted (2xx), answered when the
// receiver gave any HTTP answer at all.
func postOutboxRow(webhookURL string, body []byte) (ok, answered bool, reason string) {
	req, err := newWebhookRequest(webhookURL, body)
	if err != nil {
		return false, false, err.Error()
	}
	resp, err := webhookClient.Do(req)
	if err != nil {
		return false, false, err.Error()
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, true, fmt.Sprintf("status %d", resp.StatusCode)
	}
	return true, true, ""
}

// OutboxStats is the number of outbox rows not yet delivered and when the oldest
// of them was stored (nil when none), for /api/status.
func (store *MessageStore) OutboxStats() (int, *time.Time, error) {
	var n int
	var oldest sql.NullInt64
	if err := store.db.QueryRow("SELECT COUNT(*), MIN(created_at) FROM webhook_outbox WHERE delivered_at IS NULL").Scan(&n, &oldest); err != nil {
		return 0, nil, err
	}
	if !oldest.Valid {
		return n, nil, nil
	}
	t := time.Unix(oldest.Int64, 0).UTC()
	return n, &t, nil
}

// startWebhookOutbox retries undelivered outbox rows every 10 seconds.
func startWebhookOutbox(store *MessageStore, logger waLog.Logger) {
	ticker := time.NewTicker(10 * time.Second)
	go func() {
		deliverWebhooks(store, logger)
		for range ticker.C {
			deliverWebhooks(store, logger)
		}
	}()
}

func postWebhook(webhookURL string, payload WebhookPayload, chatJID string, logger waLog.Logger) {
	jsonData, err := json.Marshal(payload)
	if err != nil {
		logger.Warnf("Failed to marshal webhook payload: %v", err)
		return
	}
	req, err := newWebhookRequest(webhookURL, jsonData)
	if err != nil {
		logger.Warnf("Failed to build webhook request: %v", err)
		return
	}

	go func() {
		resp, err := webhookClient.Do(req)
		if err != nil {
			logger.Warnf("Failed to send webhook: %v", err)
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			logger.Infof("Webhook sent successfully for message in %s", chatJID)
		} else {
			logger.Warnf("Webhook returned status %d for message in %s", resp.StatusCode, chatJID)
		}
	}()
}

// handleBotCommand processes commands sent via WhatsApp (messages starting with !)
// Returns true if the message was a command that was handled
func handleBotCommand(client *whatsmeow.Client, messageStore *MessageStore, chatJID, content string, isFromMe bool, logger waLog.Logger) bool {
	// Only process commands from self
	if !isFromMe {
		return false
	}

	// Check if message starts with !
	if !strings.HasPrefix(content, "!") {
		return false
	}

	// Parse command and arguments
	parts := strings.Fields(content)
	if len(parts) == 0 {
		return false
	}

	command := strings.ToLower(parts[0])
	args := parts[1:]

	var response string

	switch command {
	case "!watch":
		if len(args) == 0 {
			// If no JID provided, watch current chat
			name := ""
			var dbName string
			err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&dbName)
			if err == nil && dbName != "" {
				name = dbName
			} else {
				name = chatJID
			}
			err = messageStore.AddWatchedChannel(chatJID, name)
			if err != nil {
				response = fmt.Sprintf("❌ Failed to watch: %v", err)
			} else {
				response = fmt.Sprintf("✅ Now watching: %s", name)
			}
		} else {
			// Watch specified JID
			jid := args[0]
			name := jid
			if len(args) > 1 {
				name = strings.Join(args[1:], " ")
			} else {
				var dbName string
				err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", jid).Scan(&dbName)
				if err == nil && dbName != "" {
					name = dbName
				}
			}
			err := messageStore.AddWatchedChannel(jid, name)
			if err != nil {
				response = fmt.Sprintf("❌ Failed to watch: %v", err)
			} else {
				response = fmt.Sprintf("✅ Now watching: %s", name)
			}
		}

	case "!unwatch":
		if len(args) == 0 {
			// Unwatch current chat
			err := messageStore.RemoveWatchedChannel(chatJID)
			if err != nil {
				response = fmt.Sprintf("❌ %v", err)
			} else {
				response = "✅ Stopped watching this channel"
			}
		} else {
			jid := args[0]
			err := messageStore.RemoveWatchedChannel(jid)
			if err != nil {
				response = fmt.Sprintf("❌ %v", err)
			} else {
				response = fmt.Sprintf("✅ Stopped watching: %s", jid)
			}
		}

	case "!watchlist":
		channels, err := messageStore.GetWatchedChannels()
		if err != nil {
			response = fmt.Sprintf("❌ Failed to get watch list: %v", err)
		} else if len(channels) == 0 {
			response = "📋 No channels being watched\n\nWebhook URL: " + getWebhookURL()
		} else {
			response = fmt.Sprintf("📋 Watching %d channel(s):\n", len(channels))
			for i, ch := range channels {
				response += fmt.Sprintf("%d. %s\n   └ %s\n", i+1, ch.Name, ch.JID)
			}
			response += "\nWebhook URL: " + getWebhookURL()
		}

	case "!help":
		response = `🤖 *WhatsApp Bot Commands*

*Watch List:*
!watch - Watch current chat
!watch <jid> [name] - Watch specific chat
!unwatch - Stop watching current chat
!unwatch <jid> - Stop watching specific chat
!watchlist - List all watched channels

*Tips:*
• Forward a message from a group, then reply with !watch
• Webhook URL is set via WHATSAPP_WEBHOOK_URL env var`

	default:
		// Unknown command, don't respond
		return false
	}

	// Send response back to the same chat
	if response != "" {
		go func() {
			success, msg := sendWhatsAppMessage(client, chatJID, response, "")
			if !success {
				logger.Warnf("Failed to send command response: %s", msg)
			}
		}()
	}

	logger.Infof("Processed bot command: %s", command)
	return true
}

// Start the message scheduler that checks for due messages every 30 seconds
func startScheduler(client *whatsmeow.Client, messageStore *MessageStore, logger waLog.Logger) {
	ticker := time.NewTicker(30 * time.Second)
	go func() {
		// Run once immediately on startup
		processScheduledMessages(client, messageStore, logger)

		for range ticker.C {
			processScheduledMessages(client, messageStore, logger)
		}
	}()
	logger.Infof("Message scheduler started (checking every 30 seconds)")
}

// Process all due scheduled messages
func processScheduledMessages(client *whatsmeow.Client, messageStore *MessageStore, logger waLog.Logger) {
	if !client.IsConnected() {
		return
	}

	messages, err := messageStore.GetDueScheduledMessages()
	if err != nil {
		logger.Warnf("Failed to get due scheduled messages: %v", err)
		return
	}

	for _, msg := range messages {
		logger.Infof("Processing scheduled message ID %d to %s", msg.ID, msg.Recipient)

		// Send the message
		success, resultMsg := sendWhatsAppMessage(client, msg.Recipient, msg.Message, msg.MediaPath)

		if success {
			err = messageStore.UpdateScheduledMessageStatus(msg.ID, "sent", "")
			if err != nil {
				logger.Warnf("Failed to update scheduled message status: %v", err)
			} else {
				logger.Infof("Scheduled message ID %d sent successfully", msg.ID)
			}
		} else {
			err = messageStore.UpdateScheduledMessageStatus(msg.ID, "failed", resultMsg)
			if err != nil {
				logger.Warnf("Failed to update scheduled message status: %v", err)
			} else {
				logger.Warnf("Scheduled message ID %d failed: %s", msg.ID, resultMsg)
			}
		}
	}
}

// MediaSource represents media to be sent (from various sources)
type MediaSource struct {
	Data     []byte
	Filename string
	MimeType string
}

// resolveMedia resolves media from path, URL, or base64 data
// Returns the media data, filename, and any error
func resolveMedia(mediaPath, mediaURL, mediaData, filename string) (*MediaSource, error) {
	// Priority: mediaData > mediaURL > mediaPath

	if mediaData != "" {
		// Decode base64 data
		data, err := base64.StdEncoding.DecodeString(mediaData)
		if err != nil {
			return nil, fmt.Errorf("failed to decode base64 media data: %v", err)
		}
		if filename == "" {
			filename = "file"
		}
		return &MediaSource{Data: data, Filename: filename}, nil
	}

	if mediaURL != "" {
		// Download from URL
		fmt.Printf("Downloading media from URL: %s\n", mediaURL)

		// Create HTTP client with timeout
		client := &http.Client{Timeout: 60 * time.Second}
		resp, err := client.Get(mediaURL)
		if err != nil {
			return nil, fmt.Errorf("failed to download media from URL: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("failed to download media: HTTP %d", resp.StatusCode)
		}

		// Read response body
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to read media data: %v", err)
		}

		// Determine filename from URL or Content-Disposition header
		if filename == "" {
			// Try to get filename from Content-Disposition header
			if cd := resp.Header.Get("Content-Disposition"); cd != "" {
				if idx := strings.Index(cd, "filename="); idx >= 0 {
					fn := cd[idx+9:]
					fn = strings.Trim(fn, "\"'")
					if fn != "" {
						filename = fn
					}
				}
			}
			// Fallback: extract from URL
			if filename == "" {
				urlParts := strings.Split(strings.Split(mediaURL, "?")[0], "/")
				if len(urlParts) > 0 {
					filename = urlParts[len(urlParts)-1]
				}
				if filename == "" {
					filename = "downloaded_file"
				}
			}
		}

		fmt.Printf("Downloaded %d bytes, filename: %s\n", len(data), filename)
		return &MediaSource{Data: data, Filename: filename}, nil
	}

	if mediaPath != "" {
		// Read from local file path
		data, err := os.ReadFile(mediaPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read media file: %v", err)
		}

		// Extract filename from path
		if filename == "" {
			filename = filepath.Base(mediaPath)
		}

		return &MediaSource{Data: data, Filename: filename}, nil
	}

	return nil, nil // No media provided
}

// Function to send a WhatsApp message (with optional reply support)
func sendWhatsAppMessage(client *whatsmeow.Client, recipient string, message string, mediaPath string) (bool, string) {
	return sendWhatsAppMessageWithReply(client, recipient, message, mediaPath, "", "", "", "", "")
}

// Function to send a WhatsApp message as a reply to another message
// mediaPath: local file path (for backward compatibility)
// mediaURL: remote URL to download
// mediaDataB64: base64-encoded file data
// filename: optional filename for URL or base64 data
// validatePoll returns why a poll request cannot be sent, or "". Options must be
// unique: a vote names them only by their hash.
func validatePoll(req SendPollRequest) string {
	if req.Recipient == "" {
		return "Recipient is required"
	}
	if req.Name == "" {
		return "Name is required"
	}
	if len(req.Options) < 2 {
		return "At least two options are required"
	}
	seen := map[string]bool{}
	for _, o := range req.Options {
		if o == "" || seen[o] {
			return "Options must be unique and not empty"
		}
		seen[o] = true
	}
	if req.SelectableCount < 0 || req.SelectableCount > len(req.Options) {
		return "selectable_count must be between 0 and the number of options"
	}
	return ""
}

// sendPoll sends a poll to a phone number or JID and returns its message id.
func sendPoll(client *whatsmeow.Client, req SendPollRequest) (bool, string, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp", ""
	}
	to := types.JID{User: req.Recipient, Server: "s.whatsapp.net"}
	if strings.Contains(req.Recipient, "@") {
		var err error
		if to, err = types.ParseJID(req.Recipient); err != nil {
			return false, fmt.Sprintf("Error parsing JID: %v", err), ""
		}
	}
	resp, err := client.SendMessage(context.Background(), to, client.BuildPollCreation(req.Name, req.Options, req.SelectableCount))
	if err != nil {
		return false, fmt.Sprintf("Error sending poll: %v", err), ""
	}
	return true, fmt.Sprintf("Poll sent to %s", req.Recipient), resp.ID
}

func sendWhatsAppMessageWithReply(client *whatsmeow.Client, recipient string, message string, mediaPath string, mediaURL string, mediaDataB64 string, filename string, replyToID string, replyToJID string) (bool, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp"
	}

	// Create JID for recipient
	var recipientJID types.JID
	var err error

	// Check if recipient is a JID
	isJID := strings.Contains(recipient, "@")

	if isJID {
		// Parse the JID string
		recipientJID, err = types.ParseJID(recipient)
		if err != nil {
			return false, fmt.Sprintf("Error parsing JID: %v", err)
		}
	} else {
		// Create JID from phone number
		recipientJID = types.JID{
			User:   recipient,
			Server: "s.whatsapp.net", // For personal chats
		}
	}

	msg := &waProto.Message{}

	// Create context info for replies
	var contextInfo *waProto.ContextInfo
	if replyToID != "" {
		contextInfo = &waProto.ContextInfo{
			StanzaID:    proto.String(replyToID),
			Participant: proto.String(replyToJID),
		}
	}

	// Resolve media from various sources
	media, err := resolveMedia(mediaPath, mediaURL, mediaDataB64, filename)
	if err != nil {
		return false, fmt.Sprintf("Error resolving media: %v", err)
	}

	// Check if we have media to send
	if media != nil && len(media.Data) > 0 {
		// Determine media type and mime type based on file extension
		var fileExt string
		if idx := strings.LastIndex(media.Filename, "."); idx >= 0 {
			fileExt = strings.ToLower(media.Filename[idx+1:])
		}

		var mediaType whatsmeow.MediaType
		var mimeType string

		// Handle different media types
		switch fileExt {
		// Image types
		case "jpg", "jpeg":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/jpeg"
		case "png":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/png"
		case "gif":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/gif"
		case "webp":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/webp"

		// Audio types
		case "ogg":
			mediaType = whatsmeow.MediaAudio
			mimeType = "audio/ogg; codecs=opus"

		// Video types
		case "mp4":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/mp4"
		case "avi":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/avi"
		case "mov":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/quicktime"

		// Document types (for any other file type)
		default:
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/octet-stream"
		}

		// Upload media to WhatsApp servers
		resp, err := client.Upload(context.Background(), media.Data, mediaType)
		if err != nil {
			return false, fmt.Sprintf("Error uploading media: %v", err)
		}

		fmt.Printf("Media uploaded: URL=%s, FileLength=%d\n", resp.URL, resp.FileLength)

		// Create the appropriate message type based on media type
		switch mediaType {
		case whatsmeow.MediaImage:
			msg.ImageMessage = &waProto.ImageMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				ContextInfo:   contextInfo,
			}
		case whatsmeow.MediaAudio:
			// Handle ogg audio files
			var seconds uint32 = 30 // Default fallback
			var waveform []byte = nil

			// Try to analyze the ogg file
			if strings.Contains(mimeType, "ogg") {
				analyzedSeconds, analyzedWaveform, err := analyzeOggOpus(media.Data)
				if err == nil {
					seconds = analyzedSeconds
					waveform = analyzedWaveform
				} else {
					return false, fmt.Sprintf("Failed to analyze Ogg Opus file: %v", err)
				}
			} else {
				fmt.Printf("Not an Ogg Opus file: %s\n", mimeType)
			}

			msg.AudioMessage = &waProto.AudioMessage{
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				Seconds:       proto.Uint32(seconds),
				PTT:           proto.Bool(true),
				Waveform:      waveform,
				ContextInfo:   contextInfo,
			}
		case whatsmeow.MediaVideo:
			msg.VideoMessage = &waProto.VideoMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				ContextInfo:   contextInfo,
			}
		case whatsmeow.MediaDocument:
			msg.DocumentMessage = &waProto.DocumentMessage{
				Title:         proto.String(media.Filename),
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				ContextInfo:   contextInfo,
			}
		}
	} else {
		// For text messages, use ExtendedTextMessage if replying, otherwise Conversation
		if contextInfo != nil {
			msg.ExtendedTextMessage = &waProto.ExtendedTextMessage{
				Text:        proto.String(message),
				ContextInfo: contextInfo,
			}
		} else {
			msg.Conversation = proto.String(message)
		}
	}

	// Send message
	_, err = client.SendMessage(context.Background(), recipientJID, msg)

	if err != nil {
		return false, fmt.Sprintf("Error sending message: %v", err)
	}

	return true, fmt.Sprintf("Message sent to %s", recipient)
}

// Extract reply info from a message's ContextInfo
func extractReplyInfo(msg *waProto.Message) (replyToID string, replyToSender string, replyToContent string) {
	if msg == nil {
		return "", "", ""
	}

	// Check different message types for ContextInfo
	var contextInfo *waProto.ContextInfo

	if ext := msg.GetExtendedTextMessage(); ext != nil {
		contextInfo = ext.GetContextInfo()
	} else if img := msg.GetImageMessage(); img != nil {
		contextInfo = img.GetContextInfo()
	} else if vid := msg.GetVideoMessage(); vid != nil {
		contextInfo = vid.GetContextInfo()
	} else if aud := msg.GetAudioMessage(); aud != nil {
		contextInfo = aud.GetContextInfo()
	} else if doc := msg.GetDocumentMessage(); doc != nil {
		contextInfo = doc.GetContextInfo()
	}

	if contextInfo == nil {
		return "", "", ""
	}

	replyToID = contextInfo.GetStanzaID()
	replyToSender = contextInfo.GetParticipant()

	// Extract content from quoted message
	if quotedMsg := contextInfo.GetQuotedMessage(); quotedMsg != nil {
		replyToContent = extractTextContent(quotedMsg)
		// If no text content, check for media type
		if replyToContent == "" {
			if quotedMsg.GetImageMessage() != nil {
				replyToContent = "[Image]"
			} else if quotedMsg.GetVideoMessage() != nil {
				replyToContent = "[Video]"
			} else if quotedMsg.GetAudioMessage() != nil {
				replyToContent = "[Audio]"
			} else if quotedMsg.GetDocumentMessage() != nil {
				replyToContent = "[Document]"
			} else if quotedMsg.GetStickerMessage() != nil {
				replyToContent = "[Sticker]"
			}
		}
		// Truncate if too long
		if len(replyToContent) > 100 {
			replyToContent = replyToContent[:100] + "..."
		}
	}

	return replyToID, replyToSender, replyToContent
}

// Extract media info from a message
func extractMediaInfo(msg *waProto.Message) (mediaType string, filename string, url string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64) {
	if msg == nil {
		return "", "", "", nil, nil, nil, 0
	}

	// Check for image message
	if img := msg.GetImageMessage(); img != nil {
		return "image", "image_" + time.Now().Format("20060102_150405") + ".jpg",
			img.GetURL(), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength()
	}

	// Check for video message
	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", "video_" + time.Now().Format("20060102_150405") + ".mp4",
			vid.GetURL(), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength()
	}

	// Check for audio message
	if aud := msg.GetAudioMessage(); aud != nil {
		audioType := "audio"
		if aud.GetPTT() {
			audioType = "voice_note"
		}
		return audioType, "audio_" + time.Now().Format("20060102_150405") + ".ogg",
			aud.GetURL(), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength()
	}

	// Check for document message
	if doc := msg.GetDocumentMessage(); doc != nil {
		filename := doc.GetFileName()
		if filename == "" {
			filename = "document_" + time.Now().Format("20060102_150405")
		}
		return "document", filename,
			doc.GetURL(), doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength()
	}

	// Check for sticker message
	if sticker := msg.GetStickerMessage(); sticker != nil {
		return "sticker", "sticker_" + time.Now().Format("20060102_150405") + ".webp",
			sticker.GetURL(), sticker.GetMediaKey(), sticker.GetFileSHA256(), sticker.GetFileEncSHA256(), sticker.GetFileLength()
	}

	return "", "", "", nil, nil, nil, 0
}

// Handle regular incoming messages with media support
// resolveLIDToPhone resolves a LID-based JID to its phone-number-based JID.
// WhatsApp is migrating from phone JIDs (e.g. 1234567890@s.whatsapp.net) to
// LID JIDs (e.g. 9876543210123@lid). This causes the same contact to appear
// as two separate chats. We resolve LIDs to phone JIDs so all messages for the
// same contact are stored under a single, consistent chat JID.
func resolveLIDToPhone(client *whatsmeow.Client, jid types.JID, logger waLog.Logger) (types.JID, string) {
	if jid.Server != types.HiddenUserServer {
		return jid, jid.String()
	}

	pnJID, err := client.Store.LIDs.GetPNForLID(context.Background(), jid)
	if err != nil || pnJID.IsEmpty() {
		logger.Warnf("Could not resolve LID %s to phone number: %v", jid.String(), err)
		return jid, jid.String()
	}

	logger.Infof("Resolved LID %s → phone %s", jid.String(), pnJID.String())
	return pnJID, pnJID.String()
}

// resolveLIDSender resolves a LID sender user ID to the phone number equivalent.
// This is for the sender field (just the user part, not a full JID).
func resolveLIDSender(client *whatsmeow.Client, sender string, senderJID types.JID, logger waLog.Logger) string {
	if senderJID.Server != types.HiddenUserServer {
		return sender
	}

	pnJID, err := client.Store.LIDs.GetPNForLID(context.Background(), senderJID)
	if err != nil || pnJID.IsEmpty() {
		return sender
	}

	logger.Infof("Resolved sender LID %s → phone %s", sender, pnJID.User)
	return pnJID.User
}

func handleMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger waLog.Logger) {
	// Save message to database
	// Resolve LID JIDs to phone-number JIDs for consistent storage
	resolvedChat, chatJID := resolveLIDToPhone(client, msg.Info.Chat, logger)
	sender := resolveLIDSender(client, msg.Info.Sender.User, msg.Info.Sender, logger)

	// Get appropriate chat name (pass nil for conversation since we don't have one for regular messages)
	name := GetChatName(client, messageStore, resolvedChat, chatJID, nil, sender, logger)

	// Update chat in database with the message timestamp (keeps last message time updated)
	err := messageStore.StoreChat(chatJID, name, msg.Info.Timestamp)
	if err != nil {
		logger.Warnf("Failed to store chat: %v", err)
	}

	// A vote on a poll this bridge sent carries no text: it is decrypted and
	// forwarded on its own, and not stored.
	if pollUpdate := msg.Message.GetPollUpdateMessage(); pollUpdate != nil {
		vote, err := client.DecryptPollVote(context.Background(), msg)
		if err != nil {
			logger.Warnf("Failed to decrypt poll vote %s: %v", msg.Info.ID, err)
			return
		}
		selected := make([]string, 0, len(vote.GetSelectedOptions()))
		for _, hash := range vote.GetSelectedOptions() {
			selected = append(selected, hex.EncodeToString(hash))
		}
		fmt.Printf("[%s] poll vote from %s: %d selected\n", msg.Info.Timestamp.Format("2006-01-02 15:04:05"), sender, len(selected))
		if shouldForward(chatJID, messageStore.IsChannelWatched(chatJID)) {
			sendPollVoteWebhook(messageStore, chatJID, name, msg.Info.ID, sender, msg.Info.IsFromMe, pollVoteFrom(pollUpdate, selected), msg.Info.Timestamp, logger)
		}
		return
	}

	// Extract text content
	content := extractTextContent(msg.Message)

	// Check for bot commands (messages from self starting with !)
	if content != "" && handleBotCommand(client, messageStore, chatJID, content, msg.Info.IsFromMe, logger) {
		// Command was handled, still store it but don't process further
		logger.Infof("Bot command processed: %s", content)
	}

	// Extract media info
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg.Message)

	// Extract reply info
	replyToID, replyToSender, replyToContent := extractReplyInfo(msg.Message)

	// Skip if there's no content and no media
	if content == "" && mediaType == "" {
		return
	}

	// Store message in database
	err = messageStore.StoreMessage(
		msg.Info.ID,
		chatJID,
		sender,
		content,
		msg.Info.Timestamp,
		msg.Info.IsFromMe,
		mediaType,
		filename,
		url,
		mediaKey,
		fileSHA256,
		fileEncSHA256,
		fileLength,
		replyToID,
		replyToSender,
		replyToContent,
	)

	if err != nil {
		logger.Warnf("Failed to store message: %v", err)
	} else {
		// Log message reception
		timestamp := msg.Info.Timestamp.Format("2006-01-02 15:04:05")
		direction := "←"
		if msg.Info.IsFromMe {
			direction = "→"
		}

		// Log based on message type
		if mediaType != "" {
			fmt.Printf("[%s] %s %s: [%s: %s] %s\n", timestamp, direction, sender, mediaType, filename, content)
		} else if content != "" {
			fmt.Printf("[%s] %s %s: %s\n", timestamp, direction, sender, content)
		}

		// Forward to the webhook (WHATSAPP_WEBHOOK_URL) for every direct 1:1
		// message (including unresolved @lid chats) — a support agent must react
		// to first-time senders, who can never be pre-"watched" — plus any
		// explicitly watched group channel.
		// sendWebhookNotification no-ops when no webhook URL is configured, so
		// this is inert unless WHATSAPP_WEBHOOK_URL is set.
		if shouldForward(chatJID, messageStore.IsChannelWatched(chatJID)) {
			sendWebhookNotification(chatJID, name, msg.Info.ID, sender, content, msg.Info.IsFromMe, mediaType, filename, msg.Info.Timestamp, logger)
		}
	}
}

// DownloadMediaRequest represents the request body for the download media API
type DownloadMediaRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// DownloadMediaResponse represents the response for the download media API
type DownloadMediaResponse struct {
	Success    bool   `json:"success"`
	Message    string `json:"message"`
	Filename   string `json:"filename,omitempty"`
	Path       string `json:"path,omitempty"`
	MediaURL   string `json:"media_url,omitempty"`  // Relative URL path (e.g., /api/media/...)
	PublicURL  string `json:"public_url,omitempty"` // Full public URL for external access
	MediaType  string `json:"media_type,omitempty"`
	AccessNote string `json:"access_note,omitempty"` // Instructions for accessing the media
}

// Store additional media info in the database
func (store *MessageStore) StoreMediaInfo(id, chatJID, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	_, err := store.db.Exec(
		"UPDATE messages SET url = ?, media_key = ?, file_sha256 = ?, file_enc_sha256 = ?, file_length = ? WHERE id = ? AND chat_jid = ?",
		url, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
	)
	return err
}

// Get media info from the database
func (store *MessageStore) GetMediaInfo(id, chatJID string) (string, string, string, []byte, []byte, []byte, uint64, error) {
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64

	err := store.db.QueryRow(
		"SELECT media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length FROM messages WHERE id = ? AND chat_jid = ?",
		id, chatJID,
	).Scan(&mediaType, &filename, &url, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength)

	return mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err
}

// MediaDownloader implements the whatsmeow.DownloadableMessage interface
type MediaDownloader struct {
	URL           string
	DirectPath    string
	MediaKey      []byte
	FileLength    uint64
	FileSHA256    []byte
	FileEncSHA256 []byte
	MediaType     whatsmeow.MediaType
}

// GetDirectPath implements the DownloadableMessage interface
func (d *MediaDownloader) GetDirectPath() string {
	return d.DirectPath
}

// GetURL implements the DownloadableMessage interface
func (d *MediaDownloader) GetURL() string {
	return d.URL
}

// GetMediaKey implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaKey() []byte {
	return d.MediaKey
}

// GetFileLength implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileLength() uint64 {
	return d.FileLength
}

// GetFileSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileSHA256() []byte {
	return d.FileSHA256
}

// GetFileEncSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileEncSHA256() []byte {
	return d.FileEncSHA256
}

// GetMediaType implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaType() whatsmeow.MediaType {
	return d.MediaType
}

// Function to download media from a message
func downloadMedia(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string) (bool, string, string, string, error) {
	// Query the database for the message
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64
	var err error

	// First, check if we already have this file
	chatDir := fmt.Sprintf("store/%s", strings.ReplaceAll(chatJID, ":", "_"))
	localPath := ""

	// Get media info from the database
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err = messageStore.GetMediaInfo(messageID, chatJID)

	if err != nil {
		// Try to get basic info if extended info isn't available
		err = messageStore.db.QueryRow(
			"SELECT media_type, filename FROM messages WHERE id = ? AND chat_jid = ?",
			messageID, chatJID,
		).Scan(&mediaType, &filename)

		if err != nil {
			return false, "", "", "", fmt.Errorf("failed to find message: %v", err)
		}
	}

	// Check if this is a media message
	if mediaType == "" {
		return false, "", "", "", fmt.Errorf("not a media message")
	}

	// Create directory for the chat if it doesn't exist
	if err := os.MkdirAll(chatDir, 0755); err != nil {
		return false, "", "", "", fmt.Errorf("failed to create chat directory: %v", err)
	}

	// The DB filename is derived from a second-resolution timestamp
	// (image_20060102_150405.jpg), so multiple media received in the same second
	// share a filename and would overwrite each other on disk. Prefix with the
	// message ID (unique per chat) to guarantee a distinct file per message.
	filename = messageID + "_" + filename

	// Generate a local path for the file
	localPath = fmt.Sprintf("%s/%s", chatDir, filename)

	// Get absolute path
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to get absolute path: %v", err)
	}

	// Check if file already exists
	if _, err := os.Stat(localPath); err == nil {
		// File exists, return it
		return true, mediaType, filename, absPath, nil
	}

	// If we don't have all the media info we need, we can't download
	if url == "" || len(mediaKey) == 0 || len(fileSHA256) == 0 || len(fileEncSHA256) == 0 || fileLength == 0 {
		return false, "", "", "", fmt.Errorf("incomplete media information for download")
	}

	fmt.Printf("Attempting to download media for message %s in chat %s...\n", messageID, chatJID)

	// Extract direct path from URL
	directPath := extractDirectPathFromURL(url)

	// Create a downloader that implements DownloadableMessage
	var waMediaType whatsmeow.MediaType
	switch mediaType {
	case "image":
		waMediaType = whatsmeow.MediaImage
	case "video":
		waMediaType = whatsmeow.MediaVideo
	case "audio", "voice_note": // a voice note is an AudioMessage with PTT set (see extractMediaInfo)
		waMediaType = whatsmeow.MediaAudio
	case "document":
		waMediaType = whatsmeow.MediaDocument
	default:
		return false, "", "", "", fmt.Errorf("unsupported media type: %s", mediaType)
	}

	downloader := &MediaDownloader{
		URL:           url,
		DirectPath:    directPath,
		MediaKey:      mediaKey,
		FileLength:    fileLength,
		FileSHA256:    fileSHA256,
		FileEncSHA256: fileEncSHA256,
		MediaType:     waMediaType,
	}

	// Download the media using whatsmeow client
	mediaData, err := client.Download(context.Background(), downloader)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to download media: %v", err)
	}

	// Save the downloaded media to file
	if err := os.WriteFile(localPath, mediaData, 0644); err != nil {
		return false, "", "", "", fmt.Errorf("failed to save media file: %v", err)
	}

	fmt.Printf("Successfully downloaded %s media to %s (%d bytes)\n", mediaType, absPath, len(mediaData))
	return true, mediaType, filename, absPath, nil
}

// Extract direct path from a WhatsApp media URL
func extractDirectPathFromURL(url string) string {
	// The direct path is typically in the URL, we need to extract it
	// Example URL: https://mmg.whatsapp.net/v/t62.7118-24/13812002_698058036224062_3424455886509161511_n.enc?ccb=11-4&oh=...

	// Find the path part after the domain
	parts := strings.SplitN(url, ".net/", 2)
	if len(parts) < 2 {
		return url // Return original URL if parsing fails
	}

	// Keep the full path AND query string: the ?ccb/oh/oe/_nc_sid tokens are the
	// per-file media auth that the WhatsApp CDN requires. whatsmeow appends
	// &hash=&mms-type= to this directPath, so the query must be preserved.
	return "/" + parts[1]
}

// lookupOnWhatsApp queries one number. whatsmeow's IsOnWhatsApp wants international
// format including the "+" prefix (user.go doc comment); phone here is digits only.
// No entry in the reply is an error, not "not on WhatsApp".
func lookupOnWhatsApp(ctx context.Context, phone string, query func(ctx context.Context, phones []string) ([]types.IsOnWhatsAppResponse, error)) (bool, error) {
	res, err := query(ctx, []string{"+" + phone})
	if err != nil {
		return false, err
	}
	if len(res) == 0 {
		return false, fmt.Errorf("no lookup result for number")
	}
	return res[0].IsIn, nil
}

// checkNumberHandler answers POST /api/check-number {"phone":"<digits>"} with
// {"on_whatsapp":bool}. The lookup is injected so it can be tested offline.
func checkNumberHandler(isConnected func() bool, lookup func(ctx context.Context, phone string) (bool, error)) http.HandlerFunc {
	reply := func(w http.ResponseWriter, status int, body map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(body)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Phone string `json:"phone"`
		}
		validPhone := json.NewDecoder(r.Body).Decode(&req) == nil && len(req.Phone) >= 7 && len(req.Phone) <= 15
		for _, c := range req.Phone {
			validPhone = validPhone && c >= '0' && c <= '9'
		}
		if !validPhone {
			reply(w, http.StatusBadRequest, map[string]any{"error": "invalid_phone"})
			return
		}
		if !isConnected() {
			reply(w, http.StatusServiceUnavailable, map[string]any{"error": "not_connected"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		onWhatsApp, err := lookup(ctx, req.Phone)
		if err != nil {
			fmt.Println("Number lookup failed:", err)
			reply(w, http.StatusBadGateway, map[string]any{"error": "lookup_failed"})
			return
		}
		reply(w, http.StatusOK, map[string]any{"on_whatsapp": onWhatsApp})
	}
}

// serveQRPage serves /qr: the link-a-device QR code, a waiting page, or "authenticated".
func serveQRPage(w http.ResponseWriter, r *http.Request) {
	authMutex.RLock()
	qrCode := currentQRCode
	authenticated := isAuthenticated
	authMutex.RUnlock()

	if authenticated {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>WhatsApp Authentication</title>
    <style>
        body {
            font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, Helvetica, Arial, sans-serif;
            background: linear-gradient(135deg, #667eea 0%%, #764ba2 100%%);
            margin: 0;
            padding: 20px;
            min-height: 100vh;
            display: flex;
            align-items: center;
            justify-content: center;
        }
        .container {
            background: white;
            border-radius: 20px;
            padding: 40px;
            box-shadow: 0 20px 40px rgba(0,0,0,0.1);
            text-align: center;
            max-width: 500px;
            width: 100%%;
        }
        .success-icon {
            font-size: 60px;
            color: #25D366;
            margin-bottom: 20px;
        }
        h1 {
            color: #333;
            margin-bottom: 20px;
            font-weight: 600;
        }
        .status {
            background: #E8F5E8;
            color: #155724;
            padding: 15px;
            border-radius: 10px;
            margin: 20px 0;
            border: 1px solid #C3E6CB;
        }
        .refresh-btn {
            background: #25D366;
            color: white;
            border: none;
            padding: 12px 24px;
            border-radius: 8px;
            cursor: pointer;
            font-size: 16px;
            margin-top: 20px;
            transition: background 0.3s;
        }
        .refresh-btn:hover {
            background: #20B954;
        }
    </style>
</head>
<body>
    <div class="container">
        <div class="success-icon">&#10004;</div>
        <h1>WhatsApp Authentication</h1>
        <div class="status">
            <strong>Status:</strong> Successfully authenticated and connected to WhatsApp!
        </div>
        <p>Your WhatsApp bridge is ready to use. You can now send and receive messages through the API.</p>
        <button class="refresh-btn" onclick="location.reload()">Refresh Status</button>
    </div>
</body>
</html>`)
		return
	}

	if qrCode == "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>WhatsApp Authentication</title>
    <meta http-equiv="refresh" content="3">
    <style>
        body {
            font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, Helvetica, Arial, sans-serif;
            background: linear-gradient(135deg, #667eea 0%%, #764ba2 100%%);
            margin: 0;
            padding: 20px;
            min-height: 100vh;
            display: flex;
            align-items: center;
            justify-content: center;
        }
        .container {
            background: white;
            border-radius: 20px;
            padding: 40px;
            box-shadow: 0 20px 40px rgba(0,0,0,0.1);
            text-align: center;
            max-width: 500px;
            width: 100%%;
        }
        .loading {
            font-size: 60px;
            margin-bottom: 20px;
            animation: spin 2s linear infinite;
        }
        @keyframes spin {
            0%% { transform: rotate(0deg); }
            100%% { transform: rotate(360deg); }
        }
        h1 {
            color: #333;
            margin-bottom: 20px;
            font-weight: 600;
        }
        .status {
            background: #FFF3CD;
            color: #856404;
            padding: 15px;
            border-radius: 10px;
            margin: 20px 0;
            border: 1px solid #FFEAA7;
        }
    </style>
</head>
<body>
    <div class="container">
        <div class="loading">&#8987;</div>
        <h1>WhatsApp Authentication</h1>
        <div class="status">
            <strong>Status:</strong> Generating QR code...
        </div>
        <p>Please wait while we prepare your QR code for scanning.</p>
        <p><small>This page will refresh automatically.</small></p>
    </div>
</body>
</html>`)
		return
	}

	// Generate QR code as SVG
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	qrTemplate := `<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>WhatsApp QR Code</title>
    <style>
        body {
            font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, Helvetica, Arial, sans-serif;
            background: linear-gradient(135deg, #667eea 0%%, #764ba2 100%%);
            margin: 0;
            padding: 20px;
            min-height: 100vh;
            display: flex;
            align-items: center;
            justify-content: center;
        }
        .container {
            background: white;
            border-radius: 20px;
            padding: 40px;
            box-shadow: 0 20px 40px rgba(0,0,0,0.1);
            text-align: center;
            max-width: 500px;
            width: 100%%;
        }
        .whatsapp-logo {
            font-size: 60px;
            margin-bottom: 20px;
        }
        h1 {
            color: #333;
            margin-bottom: 10px;
            font-weight: 600;
        }
        .subtitle {
            color: #666;
            margin-bottom: 30px;
            font-size: 16px;
        }
        .qr-container {
            background: #f8f9fa;
            padding: 20px;
            border-radius: 15px;
            margin: 30px 0;
            display: inline-block;
        }
        .instructions {
            background: #E3F2FD;
            color: #1565C0;
            padding: 20px;
            border-radius: 10px;
            margin: 20px 0;
            text-align: left;
        }
        .instructions h3 {
            margin-top: 0;
            color: #1565C0;
        }
        .instructions ol {
            margin: 10px 0;
            padding-left: 20px;
        }
        .instructions li {
            margin: 8px 0;
        }
        .refresh-btn {
            background: #25D366;
            color: white;
            border: none;
            padding: 12px 24px;
            border-radius: 8px;
            cursor: pointer;
            font-size: 16px;
            margin-top: 20px;
            transition: background 0.3s;
        }
        .refresh-btn:hover {
            background: #20B954;
        }
        .warning {
            background: #FFF3CD;
            color: #856404;
            padding: 15px;
            border-radius: 10px;
            margin: 20px 0;
            border: 1px solid #FFEAA7;
            font-size: 14px;
        }
    </style>
    <script src="https://cdnjs.cloudflare.com/ajax/libs/qrcode-generator/1.4.4/qrcode.min.js"></script>
    <script src="https://cdn.jsdelivr.net/npm/qrcode@1.5.3/build/qrcode.min.js"></script>
</head>
<body>
    <div class="container">
        <div class="whatsapp-logo">&#128172;</div>
        <h1>WhatsApp Web QR Code</h1>
        <p class="subtitle">Scan this QR code with your WhatsApp mobile app</p>

        <div class="qr-container">
            <canvas id="qrcode"></canvas>
        </div>

        <div class="instructions">
            <h3>How to scan:</h3>
            <ol>
                <li>Open WhatsApp on your phone</li>
                <li>Tap <strong>Menu</strong> or <strong>Settings</strong></li>
                <li>Tap <strong>Linked Devices</strong></li>
                <li>Tap <strong>Link a Device</strong></li>
                <li>Point your phone at this screen to capture the code</li>
            </ol>
        </div>

        <div class="warning">
            This QR code expires after a few minutes. Refresh the page if needed.
        </div>

        <button class="refresh-btn" onclick="location.reload()">Refresh QR Code</button>
    </div>

    <script>
        // Generate QR code using qrcode-generator library
        const qrText = "{{.QRCode}}";
        const canvas = document.getElementById('qrcode');

        try {
            const qr = qrcode(0, 'L');
            qr.addData(qrText);
            qr.make();

            const moduleCount = qr.getModuleCount();
            const cellSize = Math.max(6, Math.floor(320 / moduleCount));
            const canvasSize = cellSize * moduleCount;

            canvas.width = canvasSize;
            canvas.height = canvasSize;

            const ctx = canvas.getContext('2d');
            ctx.fillStyle = '#FFFFFF';
            ctx.fillRect(0, 0, canvasSize, canvasSize);

            ctx.imageSmoothingEnabled = false;
            for (let row = 0; row < moduleCount; row++) {
                for (let col = 0; col < moduleCount; col++) {
                    if (qr.isDark(row, col)) {
                        ctx.fillStyle = '#000000';
                        ctx.fillRect(col * cellSize, row * cellSize, cellSize, cellSize);
                    }
                }
            }
        } catch (error) {
            if (typeof QRCode !== 'undefined') {
                try {
                    const ctx = canvas.getContext('2d');
                    ctx.clearRect(0, 0, canvas.width, canvas.height);

                    QRCode.toCanvas(canvas, qrText, {
                        width: 320,
                        margin: 2,
                        color: {
                            dark: '#000000',
                            light: '#FFFFFF'
                        },
                        errorCorrectionLevel: 'L'
                    }, function(error) {
                        if (error) {
                            canvas.parentElement.innerHTML = '<p style="color: red;">Both QR code methods failed. Please refresh the page.</p>';
                        }
                    });
                } catch (error2) {
                    canvas.parentElement.innerHTML = '<p style="color: red;">All QR code generation methods failed: ' + error.message + '</p>';
                }
            } else {
                canvas.parentElement.innerHTML = '<p style="color: red;">QR Code generation failed: ' + error.message + '</p>';
            }
        }

        // Reload every 5 seconds: WhatsApp replaces the code every 20 seconds
        setTimeout(() => {
            location.reload();
        }, 5000);
    </script>
</body>
</html>`

	tmpl, err := template.New("qr").Parse(qrTemplate)
	if err != nil {
		http.Error(w, "Template error", http.StatusInternalServerError)
		return
	}

	// Properly escape QR code for JavaScript template
	escapedQR := strings.ReplaceAll(qrCode, `\`, `\\`)
	escapedQR = strings.ReplaceAll(escapedQR, `"`, `\"`)
	escapedQR = strings.ReplaceAll(escapedQR, "\n", "\\n")
	escapedQR = strings.ReplaceAll(escapedQR, "\r", "\\r")

	data := struct {
		QRCode string
	}{
		QRCode: escapedQR,
	}

	err = tmpl.Execute(w, data)
	if err != nil {
		http.Error(w, "Template execution error", http.StatusInternalServerError)
	}
}

// Start a REST API server to expose the WhatsApp client functionality
func startRESTServer(client *whatsmeow.Client, messageStore *MessageStore, port int) {
	// Handler for checking whether a number is on WhatsApp.
	http.HandleFunc("/api/check-number", checkNumberHandler(client.IsConnected, func(ctx context.Context, phone string) (bool, error) {
		return lookupOnWhatsApp(ctx, phone, client.IsOnWhatsApp)
	}))

	// Handler for sending messages
	http.HandleFunc("/api/send", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.Recipient == "" {
			http.Error(w, "Recipient is required", http.StatusBadRequest)
			return
		}

		if req.Message == "" && req.MediaPath == "" && req.MediaURL == "" && req.MediaData == "" {
			http.Error(w, "Message, media_path, media_url, or media_data is required", http.StatusBadRequest)
			return
		}

		fmt.Println("Received request to send message", req.Message, "media_path:", req.MediaPath, "media_url:", req.MediaURL, "reply_to:", req.ReplyToID)

		// Send the message (with optional reply support)
		success, message := sendWhatsAppMessageWithReply(client, req.Recipient, req.Message, req.MediaPath, req.MediaURL, req.MediaData, req.Filename, req.ReplyToID, req.ReplyToJID)
		fmt.Println("Message sent", success, message)
		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Set appropriate status code
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}

		// Send response
		json.NewEncoder(w).Encode(SendMessageResponse{
			Success: success,
			Message: message,
		})
	})

	// Handler for sending a poll
	http.HandleFunc("/api/poll", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req SendPollRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if msg := validatePoll(req); msg != "" {
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
		success, message, id := sendPoll(client, req)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(SendPollResponse{Success: success, Message: message, ID: id})
	})

	// Handler for catching up on messages missed by the webhook consumer
	http.HandleFunc("/api/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")

		after, err := time.Parse(time.RFC3339, r.URL.Query().Get("after"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "after must be RFC3339"})
			return
		}
		limit := 500
		if v := r.URL.Query().Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]string{"error": "limit must be a positive integer"})
				return
			}
			limit = min(n, 1000)
		}

		messages, err := messageStore.MessagesAfter(after, limit)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"messages": messages})
	})

	// Handler for downloading media
	http.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req DownloadMediaRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.MessageID == "" || req.ChatJID == "" {
			http.Error(w, "Message ID and Chat JID are required", http.StatusBadRequest)
			return
		}

		// Download the media
		success, mediaType, filename, path, err := downloadMedia(client, messageStore, req.MessageID, req.ChatJID)

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Handle download result
		if !success || err != nil {
			errMsg := "Unknown error"
			if err != nil {
				errMsg = err.Error()
			}

			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(DownloadMediaResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to download media: %s", errMsg),
			})
			return
		}

		// Generate URL path for the media file
		// The path is relative to "store/", so we extract that part
		// Path format: /abs/path/to/store/<chat_jid>/<filename>
		// We need to construct URL as /api/media/<chat_jid>/<filename>
		chatDirSafe := strings.ReplaceAll(req.ChatJID, ":", "_")
		mediaURL := fmt.Sprintf("/api/media/%s/%s", chatDirSafe, filename)

		// Get public base URL and construct full public URL
		publicBaseURL := getPublicBaseURL()
		publicURL := publicBaseURL + mediaURL

		// Generate access note based on whether public URL is configured
		var accessNote string
		if os.Getenv("WHATSAPP_PUBLIC_URL") != "" {
			accessNote = fmt.Sprintf("Media is accessible at the public_url. You can fetch it directly using: curl '%s'", publicURL)
		} else {
			accessNote = fmt.Sprintf("Media is stored locally at: %s. For remote access, set WHATSAPP_PUBLIC_URL environment variable.", path)
		}

		// Send successful response
		json.NewEncoder(w).Encode(DownloadMediaResponse{
			Success:    true,
			Message:    fmt.Sprintf("Successfully downloaded %s media", mediaType),
			Filename:   filename,
			Path:       path,
			MediaURL:   mediaURL,
			PublicURL:  publicURL,
			MediaType:  mediaType,
			AccessNote: accessNote,
		})
	})

	// Handler for serving media files via HTTP
	http.HandleFunc("/api/media/", func(w http.ResponseWriter, r *http.Request) {
		// Only allow GET requests
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Extract the path after /api/media/
		// Expected format: /api/media/<chat_jid>/<filename>
		pathParts := strings.TrimPrefix(r.URL.Path, "/api/media/")
		if pathParts == "" {
			http.Error(w, "Invalid media path", http.StatusBadRequest)
			return
		}

		// Security: prevent path traversal attacks
		if strings.Contains(pathParts, "..") {
			http.Error(w, "Invalid path", http.StatusBadRequest)
			return
		}

		// Construct the full file path
		filePath := filepath.Join("store", pathParts)

		// Check if file exists
		if _, err := os.Stat(filePath); os.IsNotExist(err) {
			http.Error(w, "File not found", http.StatusNotFound)
			return
		}

		// Determine content type based on file extension
		ext := strings.ToLower(filepath.Ext(filePath))
		contentType := "application/octet-stream"
		switch ext {
		case ".jpg", ".jpeg":
			contentType = "image/jpeg"
		case ".png":
			contentType = "image/png"
		case ".gif":
			contentType = "image/gif"
		case ".webp":
			contentType = "image/webp"
		case ".mp4":
			contentType = "video/mp4"
		case ".avi":
			contentType = "video/avi"
		case ".mov":
			contentType = "video/quicktime"
		case ".ogg":
			contentType = "audio/ogg"
		case ".mp3":
			contentType = "audio/mpeg"
		case ".pdf":
			contentType = "application/pdf"
		}

		w.Header().Set("Content-Type", contentType)
		http.ServeFile(w, r, filePath)
	})

	// Handler for scheduling messages
	http.HandleFunc("/api/schedule", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.Method {
		case http.MethodPost:
			// Schedule a new message
			var req ScheduleMessageRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(ScheduleMessageResponse{
					Success: false,
					Message: "Invalid request format",
				})
				return
			}

			// Validate request
			if req.Recipient == "" {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(ScheduleMessageResponse{
					Success: false,
					Message: "Recipient is required",
				})
				return
			}

			if req.Message == "" && req.MediaPath == "" {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(ScheduleMessageResponse{
					Success: false,
					Message: "Message or media path is required",
				})
				return
			}

			if req.ScheduledTime == "" {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(ScheduleMessageResponse{
					Success: false,
					Message: "Scheduled time is required",
				})
				return
			}

			// Parse scheduled time (ISO 8601 format)
			scheduledTime, err := time.Parse(time.RFC3339, req.ScheduledTime)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(ScheduleMessageResponse{
					Success: false,
					Message: fmt.Sprintf("Invalid scheduled_time format. Use ISO 8601 (RFC3339): %v", err),
				})
				return
			}

			// Check if scheduled time is in the future
			if scheduledTime.Before(time.Now()) {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(ScheduleMessageResponse{
					Success: false,
					Message: "Scheduled time must be in the future",
				})
				return
			}

			// Store scheduled message
			id, err := messageStore.StoreScheduledMessage(req.Recipient, req.Message, req.MediaPath, scheduledTime)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(ScheduleMessageResponse{
					Success: false,
					Message: fmt.Sprintf("Failed to schedule message: %v", err),
				})
				return
			}

			// Get the created message
			msg, _ := messageStore.GetScheduledMessage(id)

			json.NewEncoder(w).Encode(ScheduleMessageResponse{
				Success: true,
				Message: fmt.Sprintf("Message scheduled for %s", scheduledTime.Format(time.RFC3339)),
				ID:      id,
				Data:    msg,
			})

		case http.MethodGet:
			// List scheduled messages
			status := r.URL.Query().Get("status")
			messages, err := messageStore.GetScheduledMessages(status)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": fmt.Sprintf("Failed to get scheduled messages: %v", err),
				})
				return
			}

			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"data":    messages,
				"count":   len(messages),
			})

		case http.MethodDelete:
			// Delete a scheduled message (requires id query param)
			idStr := r.URL.Query().Get("id")
			if idStr == "" {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(ScheduleMessageResponse{
					Success: false,
					Message: "Message ID is required",
				})
				return
			}

			id, err := strconv.ParseInt(idStr, 10, 64)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(ScheduleMessageResponse{
					Success: false,
					Message: "Invalid message ID",
				})
				return
			}

			err = messageStore.DeleteScheduledMessage(id)
			if err != nil {
				w.WriteHeader(http.StatusNotFound)
				json.NewEncoder(w).Encode(ScheduleMessageResponse{
					Success: false,
					Message: err.Error(),
				})
				return
			}

			json.NewEncoder(w).Encode(ScheduleMessageResponse{
				Success: true,
				Message: "Scheduled message cancelled",
				ID:      id,
			})

		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
			json.NewEncoder(w).Encode(ScheduleMessageResponse{
				Success: false,
				Message: "Method not allowed",
			})
		}
	})

	// Webhook handler for external scheduling triggers
	http.HandleFunc("/api/webhook/schedule", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			json.NewEncoder(w).Encode(ScheduleMessageResponse{
				Success: false,
				Message: "Method not allowed",
			})
			return
		}

		var req ScheduleMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(ScheduleMessageResponse{
				Success: false,
				Message: "Invalid request format",
			})
			return
		}

		// Validate request
		if req.Recipient == "" || (req.Message == "" && req.MediaPath == "") {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(ScheduleMessageResponse{
				Success: false,
				Message: "Recipient and message/media_path are required",
			})
			return
		}

		// If no scheduled time provided, send immediately
		if req.ScheduledTime == "" {
			success, resultMsg := sendWhatsAppMessage(client, req.Recipient, req.Message, req.MediaPath)
			if !success {
				w.WriteHeader(http.StatusInternalServerError)
			}
			json.NewEncoder(w).Encode(ScheduleMessageResponse{
				Success: success,
				Message: resultMsg,
			})
			return
		}

		// Parse and schedule for later
		scheduledTime, err := time.Parse(time.RFC3339, req.ScheduledTime)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(ScheduleMessageResponse{
				Success: false,
				Message: fmt.Sprintf("Invalid scheduled_time format: %v", err),
			})
			return
		}

		// If scheduled time is in the past or within 30 seconds, send immediately
		if time.Until(scheduledTime) < 30*time.Second {
			success, resultMsg := sendWhatsAppMessage(client, req.Recipient, req.Message, req.MediaPath)
			if !success {
				w.WriteHeader(http.StatusInternalServerError)
			}
			json.NewEncoder(w).Encode(ScheduleMessageResponse{
				Success: success,
				Message: resultMsg,
			})
			return
		}

		// Schedule for later
		id, err := messageStore.StoreScheduledMessage(req.Recipient, req.Message, req.MediaPath, scheduledTime)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(ScheduleMessageResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to schedule: %v", err),
			})
			return
		}

		msg, _ := messageStore.GetScheduledMessage(id)
		json.NewEncoder(w).Encode(ScheduleMessageResponse{
			Success: true,
			Message: fmt.Sprintf("Scheduled for %s", scheduledTime.Format(time.RFC3339)),
			ID:      id,
			Data:    msg,
		})
	})

	// Handler for archiving/unarchiving chats
	http.HandleFunc("/api/archive", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "Method not allowed",
			})
			return
		}

		var req struct {
			JID     string `json:"jid"`
			Archive bool   `json:"archive"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "Invalid request format",
			})
			return
		}

		if req.JID == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "JID is required",
			})
			return
		}

		// Parse the JID
		targetJID, err := types.ParseJID(req.JID)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("Invalid JID: %v", err),
			})
			return
		}

		// Check if client is connected
		if !client.IsConnected() {
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "Not connected to WhatsApp",
			})
			return
		}

		// Build and send the archive app state patch
		patch := appstate.BuildArchive(targetJID, req.Archive, time.Time{}, nil)
		err = client.SendAppState(context.Background(), patch)
		if err != nil {
			// Check if this is an LTHash mismatch / 409 conflict error
			errStr := err.Error()
			if strings.Contains(errStr, "LTHash") || strings.Contains(errStr, "409") || strings.Contains(errStr, "conflict") {
				fmt.Printf("App state desync detected for archive operation, performing full resync of regular_low...\n")

				// Force a full resync of the regular_low app state
				resyncErr := client.FetchAppState(context.Background(), appstate.WAPatchRegularLow, true, false)
				if resyncErr != nil {
					fmt.Printf("Warning: app state resync failed: %v\n", resyncErr)
				} else {
					fmt.Printf("App state resync completed, retrying archive operation...\n")
				}

				// Retry the archive operation regardless of resync result
				patch = appstate.BuildArchive(targetJID, req.Archive, time.Time{}, nil)
				err = client.SendAppState(context.Background(), patch)
			}

			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": fmt.Sprintf("Failed to archive chat: %v", err),
				})
				return
			}
		}

		// Update the archived status in the local database
		err = messageStore.SetChatArchived(req.JID, req.Archive)
		if err != nil {
			// Log the error but don't fail the request since WhatsApp was updated successfully
			fmt.Printf("Warning: Could not update archived status in database: %v\n", err)
		}

		action := "archived"
		if !req.Archive {
			action = "unarchived"
		}

		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Chat %s successfully", action),
			"jid":     req.JID,
			"archive": req.Archive,
		})
	})

	// Handler for resyncing app state (fixes LTHash desync issues)
	http.HandleFunc("/api/resync-state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "Method not allowed",
			})
			return
		}

		// Check if client is connected
		if !client.IsConnected() {
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "Not connected to WhatsApp",
			})
			return
		}

		// Parse optional request body for specific state names
		var req struct {
			Names []string `json:"names"` // e.g., ["regular_low", "regular_high"]
			Force bool     `json:"force"` // wipe local app state tables before fetching (fixes corrupt LTHash)
		}
		// Body is optional - if empty or invalid, resync all states
		json.NewDecoder(r.Body).Decode(&req)

		// Map of valid state names
		stateNames := map[string]appstate.WAPatchName{
			"regular_low":          appstate.WAPatchRegularLow,
			"regular_high":         appstate.WAPatchRegularHigh,
			"regular":              appstate.WAPatchRegular,
			"critical_block":       appstate.WAPatchCriticalBlock,
			"critical_unblock_low": appstate.WAPatchCriticalUnblockLow,
		}

		// Determine which states to resync
		var toResync []appstate.WAPatchName
		if len(req.Names) > 0 {
			for _, name := range req.Names {
				if patchName, ok := stateNames[name]; ok {
					toResync = append(toResync, patchName)
				}
			}
		}
		if len(toResync) == 0 {
			// Default: resync the most commonly problematic states
			toResync = []appstate.WAPatchName{
				appstate.WAPatchRegularLow,
				appstate.WAPatchRegularHigh,
			}
		}

		// When force=true, wipe the local app state snapshot from SQLite before
		// fetching. A normal FetchAppState(true) still tries to verify the local
		// snapshot's LTHash before applying server patches — if the snapshot itself
		// is corrupt the verification fails and the resync cannot recover. Wiping
		// the rows resets the local version to 0, so WhatsApp sends a full fresh
		// snapshot instead of incremental patches, bypassing the broken LTHash.
		if req.Force {
			fmt.Printf("Force resync requested — wiping local app state tables before fetching\n")
			wipeDB, wipeErr := sql.Open("sqlite3", "file:store/whatsapp.db?_foreign_keys=off")
			if wipeErr != nil {
				fmt.Printf("Warning: could not open whatsapp.db for wipe: %v\n", wipeErr)
			} else {
				defer wipeDB.Close()
				for _, name := range toResync {
					nameStr := string(name)
					_, err1 := wipeDB.ExecContext(context.Background(),
						"DELETE FROM whatsmeow_app_state_version WHERE name=?", nameStr)
					_, err2 := wipeDB.ExecContext(context.Background(),
						"DELETE FROM whatsmeow_app_state_mutation_macs WHERE name=?", nameStr)
					if err1 != nil || err2 != nil {
						fmt.Printf("Warning: wipe of %s partial — version_err=%v macs_err=%v\n", nameStr, err1, err2)
					} else {
						fmt.Printf("Wiped local app state for %s\n", nameStr)
					}
				}
			}
		}

		results := make([]map[string]interface{}, 0, len(toResync))
		allSuccess := true
		for _, name := range toResync {
			fmt.Printf("Resyncing app state: %s (force=%v)\n", name, req.Force)
			err := client.FetchAppState(context.Background(), name, true, false)
			result := map[string]interface{}{
				"name":    string(name),
				"success": err == nil,
			}
			if err != nil {
				result["error"] = err.Error()
				allSuccess = false
				fmt.Printf("Failed to resync %s: %v\n", name, err)
			} else {
				fmt.Printf("Successfully resynced %s\n", name)
			}
			results = append(results, result)
		}

		status := http.StatusOK
		if !allSuccess {
			status = http.StatusInternalServerError
		}
		action := "Resynced"
		if req.Force {
			action = "Force-resynced"
		}
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": allSuccess,
			"message": fmt.Sprintf("%s %d app state(s)", action, len(toResync)),
			"force":   req.Force,
			"results": results,
		})
	})

	// Handler for managing watched channels
	http.HandleFunc("/api/watch", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.Method {
		case http.MethodPost:
			// Add a channel to watch list
			var req struct {
				JID  string `json:"jid"`
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": "Invalid request format",
				})
				return
			}

			if req.JID == "" {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": "JID is required",
				})
				return
			}

			// If no name provided, try to get it from the database
			name := req.Name
			if name == "" {
				var dbName string
				err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", req.JID).Scan(&dbName)
				if err == nil && dbName != "" {
					name = dbName
				} else {
					name = req.JID
				}
			}

			err := messageStore.AddWatchedChannel(req.JID, name)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": fmt.Sprintf("Failed to add watched channel: %v", err),
				})
				return
			}

			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"message": fmt.Sprintf("Now watching channel: %s", name),
				"jid":     req.JID,
				"name":    name,
			})

		case http.MethodGet:
			// List all watched channels
			channels, err := messageStore.GetWatchedChannels()
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": fmt.Sprintf("Failed to get watched channels: %v", err),
				})
				return
			}

			json.NewEncoder(w).Encode(map[string]interface{}{
				"success":     true,
				"channels":    channels,
				"count":       len(channels),
				"webhook_url": getWebhookURL(),
			})

		case http.MethodDelete:
			// Remove a channel from watch list
			jid := r.URL.Query().Get("jid")
			if jid == "" {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": "JID query parameter is required",
				})
				return
			}

			err := messageStore.RemoveWatchedChannel(jid)
			if err != nil {
				w.WriteHeader(http.StatusNotFound)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": err.Error(),
				})
				return
			}

			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"message": "Channel removed from watch list",
				"jid":     jid,
			})

		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "Method not allowed",
			})
		}
	})

	// Handler for getting group info (including members)
	http.HandleFunc("/api/group", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "Method not allowed. Use GET with ?jid=<group_jid>",
			})
			return
		}

		// Get group JID from query parameter
		groupJID := r.URL.Query().Get("jid")
		if groupJID == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "JID query parameter is required",
			})
			return
		}

		// Parse the JID
		jid, err := types.ParseJID(groupJID)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("Invalid JID: %v", err),
			})
			return
		}

		// Verify it's a group JID
		if jid.Server != "g.us" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "JID must be a group (ending with @g.us)",
			})
			return
		}

		// Check if client is connected
		if !client.IsConnected() {
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "Not connected to WhatsApp",
			})
			return
		}

		// Get group info
		groupInfo, err := client.GetGroupInfo(context.Background(), jid)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("Failed to get group info: %v", err),
			})
			return
		}

		// Build participants list
		participants := make([]map[string]interface{}, 0)
		for _, p := range groupInfo.Participants {
			participant := map[string]interface{}{
				"jid":            p.JID.String(),
				"is_admin":       p.IsAdmin,
				"is_super_admin": p.IsSuperAdmin,
			}
			// Try to get contact name
			contact, err := client.Store.Contacts.GetContact(context.Background(), p.JID)
			if err == nil && contact.FullName != "" {
				participant["name"] = contact.FullName
			} else if contact.PushName != "" {
				participant["name"] = contact.PushName
			}
			participants = append(participants, participant)
		}

		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":           true,
			"jid":               groupJID,
			"name":              groupInfo.Name,
			"topic":             groupInfo.Topic,
			"created_at":        groupInfo.GroupCreated,
			"owner_jid":         groupInfo.OwnerJID.String(),
			"participants":      participants,
			"participant_count": len(participants),
		})
	})

	// Handler for managing group members (add/remove)
	http.HandleFunc("/api/group/members", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		// Check if client is connected
		if !client.IsConnected() {
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "Not connected to WhatsApp",
			})
			return
		}

		switch r.Method {
		case http.MethodPost:
			// Add member(s) to group
			var req struct {
				GroupJID     string   `json:"group_jid"`
				Participants []string `json:"participants"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": "Invalid request format",
				})
				return
			}

			if req.GroupJID == "" {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": "group_jid is required",
				})
				return
			}

			if len(req.Participants) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": "participants array is required and must not be empty",
				})
				return
			}

			// Parse group JID
			groupJID, err := types.ParseJID(req.GroupJID)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": fmt.Sprintf("Invalid group JID: %v", err),
				})
				return
			}

			// Parse participant JIDs
			participantJIDs := make([]types.JID, 0)
			for _, p := range req.Participants {
				// If no @ sign, assume it's a phone number
				if !strings.Contains(p, "@") {
					p = p + "@s.whatsapp.net"
				}
				pJID, err := types.ParseJID(p)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					json.NewEncoder(w).Encode(map[string]interface{}{
						"success": false,
						"message": fmt.Sprintf("Invalid participant JID %s: %v", p, err),
					})
					return
				}
				participantJIDs = append(participantJIDs, pJID)
			}

			// Add participants to group
			result, err := client.UpdateGroupParticipants(context.Background(), groupJID, participantJIDs, whatsmeow.ParticipantChangeAdd)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": fmt.Sprintf("Failed to add participants: %v", err),
				})
				return
			}

			// Build result info
			resultInfo := make([]map[string]interface{}, 0)
			for _, r := range result {
				info := map[string]interface{}{
					"jid":   r.JID.String(),
					"error": "",
				}
				if r.Error != 0 {
					info["error"] = fmt.Sprintf("Error code: %d", r.Error)
				}
				if r.AddRequest != nil {
					info["add_request"] = r.AddRequest.Code
				}
				resultInfo = append(resultInfo, info)
			}

			json.NewEncoder(w).Encode(map[string]interface{}{
				"success":   true,
				"message":   fmt.Sprintf("Processed %d participant(s)", len(participantJIDs)),
				"group_jid": req.GroupJID,
				"results":   resultInfo,
			})

		case http.MethodDelete:
			// Remove member(s) from group
			var req struct {
				GroupJID     string   `json:"group_jid"`
				Participants []string `json:"participants"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": "Invalid request format",
				})
				return
			}

			if req.GroupJID == "" {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": "group_jid is required",
				})
				return
			}

			if len(req.Participants) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": "participants array is required and must not be empty",
				})
				return
			}

			// Parse group JID
			groupJID, err := types.ParseJID(req.GroupJID)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": fmt.Sprintf("Invalid group JID: %v", err),
				})
				return
			}

			// Parse participant JIDs
			participantJIDs := make([]types.JID, 0)
			for _, p := range req.Participants {
				// If no @ sign, assume it's a phone number
				if !strings.Contains(p, "@") {
					p = p + "@s.whatsapp.net"
				}
				pJID, err := types.ParseJID(p)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					json.NewEncoder(w).Encode(map[string]interface{}{
						"success": false,
						"message": fmt.Sprintf("Invalid participant JID %s: %v", p, err),
					})
					return
				}
				participantJIDs = append(participantJIDs, pJID)
			}

			// Remove participants from group
			result, err := client.UpdateGroupParticipants(context.Background(), groupJID, participantJIDs, whatsmeow.ParticipantChangeRemove)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": fmt.Sprintf("Failed to remove participants: %v", err),
				})
				return
			}

			// Build result info
			resultInfo := make([]map[string]interface{}, 0)
			for _, r := range result {
				info := map[string]interface{}{
					"jid":   r.JID.String(),
					"error": "",
				}
				if r.Error != 0 {
					info["error"] = fmt.Sprintf("Error code: %d", r.Error)
				}
				resultInfo = append(resultInfo, info)
			}

			json.NewEncoder(w).Encode(map[string]interface{}{
				"success":   true,
				"message":   fmt.Sprintf("Processed %d participant(s)", len(participantJIDs)),
				"group_jid": req.GroupJID,
				"results":   resultInfo,
			})

		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": "Method not allowed. Use POST to add members, DELETE to remove members",
			})
		}
	})

	// Handler for QR code HTML page
	http.HandleFunc("/qr", serveQRPage)

	// Handler for status dashboard
	http.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "status.html")
	})

	// Handler for status API (for dashboard JS)
	http.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		authMutex.RLock()
		authenticated := isAuthenticated
		qrCode := currentQRCode
		authMutex.RUnlock()

		// Get database stats
		var msgCount, chatCount int64
		var lastSyncTime *time.Time
		var dbSize int64

		if messageStore != nil {
			// Get message count
			err := messageStore.db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&msgCount)
			if err != nil {
				msgCount = 0
			}

			// Get chat count
			err = messageStore.db.QueryRow("SELECT COUNT(*) FROM chats").Scan(&chatCount)
			if err != nil {
				chatCount = 0
			}

			// Get last message time
			var lastMsg string
			err = messageStore.db.QueryRow("SELECT MAX(timestamp) FROM messages").Scan(&lastMsg)
			if err == nil && lastMsg != "" {
				// The mattn/go-sqlite3 driver stores time.Time values with a timezone
				// offset (e.g. "2026-06-10 11:55:07+02:00"), while the history-sync path
				// writes "2006-01-02 15:04:05" without a zone. Try both layouts.
				for _, layout := range []string{"2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05"} {
					if t, err := time.Parse(layout, lastMsg); err == nil {
						lastSyncTime = &t
						break
					}
				}
			}

			// Get database file size
			if info, err := os.Stat("store/messages.db"); err == nil {
				dbSize = info.Size()
			}
		}

		status := map[string]interface{}{
			"sync_status": map[string]interface{}{
				"active":        authenticated && client.IsConnected(),
				"authenticated": authenticated,
				"connected":     client.IsConnected(),
			},
			"bridge_status": map[string]interface{}{
				"running":        true,
				"authenticated":  authenticated,
				"api_responsive": true,
			},
			"statistics": map[string]interface{}{
				"message_count":    msgCount,
				"chat_count":       chatCount,
				"last_sync_time":   lastSyncTime,
				"database_size_mb": float64(dbSize) / (1024 * 1024),
				"database_exists":  true,
			},
			"authentication": map[string]interface{}{
				"has_qr_code": qrCode != "",
				"qr_url":      fmt.Sprintf("%s/qr", getPublicBaseURL()),
			},
			"last_check": time.Now(),
			"error":      nil,
		}
		if messageStore != nil {
			if pending, oldest, err := messageStore.OutboxStats(); err != nil {
				status["webhook_outbox"] = map[string]interface{}{"error": err.Error()}
			} else {
				status["webhook_outbox"] = map[string]interface{}{"pending": pending, "oldest": oldest}
			}
		}

		json.NewEncoder(w).Encode(status)
	})

	// Handler for authentication status API
	http.HandleFunc("/api/auth-status", func(w http.ResponseWriter, r *http.Request) {
		authMutex.RLock()
		authenticated := isAuthenticated
		qrCode := currentQRCode
		authMutex.RUnlock()

		w.Header().Set("Content-Type", "application/json")
		response := map[string]interface{}{
			"authenticated": authenticated,
			"has_qr_code":   qrCode != "",
			"qr_url":        fmt.Sprintf("%s/qr", getPublicBaseURL()),
		}

		json.NewEncoder(w).Encode(response)
	})

	// Start the server
	serverAddr := fmt.Sprintf(":%d", port)
	fmt.Printf("Starting REST API server on %s...\n", serverAddr)

	// Bind the port synchronously, before the caller connects to WhatsApp. If
	// another bridge instance already owns this port, fail now and exit -- this
	// prevents a duplicate from connecting to WhatsApp and StreamReplacing the
	// existing instance off its session, which silently breaks sending.
	listener, err := net.Listen("tcp", serverAddr)
	if err != nil {
		fmt.Printf("FATAL: cannot bind REST API server on %s (another bridge instance running?): %v\n", serverAddr, err)
		os.Exit(1)
	}

	// Serve in a goroutine so it doesn't block.
	go func() {
		if err := http.Serve(listener, nil); err != nil {
			fmt.Printf("FATAL: REST API server on %s failed: %v\n", serverAddr, err)
			os.Exit(1)
		}
	}()
}

// handleLoggedOut marks the bridge logged out, then waits (up to timeout) until
// whatsmeow has deleted the device from the store, which it does just after
// sending LoggedOut. The caller then exits, and the restart starts the QR flow.
func handleLoggedOut(logger waLog.Logger, deviceGone func() bool, timeout time.Duration) {
	authMutex.Lock()
	isAuthenticated = false
	currentQRCode = ""
	authMutex.Unlock()
	logger.Warnf("Device logged out; exiting for a restart into the QR flow")

	deadline := time.Now().Add(timeout)
	for !deviceGone() {
		if time.Now().After(deadline) {
			logger.Errorf("Device still in the store %v after logout; exiting anyway", timeout)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// runQRLoop shows each pairing code from qrChan on /qr and the terminal.
// It returns true when the phone linked, false when the channel closed without
// a link; the code on /qr is then cleared.
func runQRLoop(qrChan <-chan whatsmeow.QRChannelItem) bool {
	// Print QR code for pairing with phone and update global state
	for evt := range qrChan {
		if evt.Event == "code" {
			// Update QR code if it's different or if we haven't set one yet
			authMutex.Lock()
			if currentQRCode != evt.Code || currentQRCode == "" {
				// Prevent too rapid updates of the same QR code (spam protection)
				if currentQRCode == evt.Code && time.Since(lastQRUpdate) < 5*time.Second {
					authMutex.Unlock()
					fmt.Printf("QR code spam protection - same code too soon\n")
				} else {
					currentQRCode = evt.Code
					isAuthenticated = false
					lastQRUpdate = time.Now()

					// Debug: Print raw QR code to see what it contains
					fmt.Printf("DEBUG - Raw QR Code: %q\n", evt.Code)

					authMutex.Unlock()

					fmt.Println("\nScan this QR code with your WhatsApp app:")
					qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
					fmt.Printf("\nQR Code is also available at: %s/qr\n", getPublicBaseURL())
				}
			} else {
				authMutex.Unlock()
				fmt.Printf("QR code unchanged, still available at: %s/qr\n", getPublicBaseURL())
			}
		} else if evt.Event == "success" {
			// Update authentication state
			authMutex.Lock()
			currentQRCode = ""
			isAuthenticated = true
			authMutex.Unlock()

			return true
		} else {
			fmt.Printf("QR pairing event %q (error: %v)\n", evt.Event, evt.Error)
		}
	}
	// whatsmeow closes the channel right after its final event (timeout,
	// error, err-*). Without a link the last code is dead: take it off /qr.
	authMutex.Lock()
	currentQRCode = ""
	authMutex.Unlock()
	return false
}

func main() {
	// Set up logger
	logger := waLog.Stdout("Client", "INFO", true)
	logger.Infof("Starting WhatsApp client...")

	// Create database connection for storing session data
	dbLog := waLog.Stdout("Database", "INFO", true)

	// Create directory for database if it doesn't exist
	if err := os.MkdirAll("store", 0755); err != nil {
		logger.Errorf("Failed to create store directory: %v", err)
		return
	}

	container, err := sqlstore.New(context.Background(), "sqlite3", "file:store/whatsapp.db?_foreign_keys=on", dbLog)
	if err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		return
	}

	// Get device store - This contains session information
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		if err == sql.ErrNoRows {
			// No device exists, create one
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			logger.Errorf("Failed to get device: %v", err)
			return
		}
	}

	// Create client instance
	client := whatsmeow.NewClient(deviceStore, logger)
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		return
	}

	// Initialize message store
	messageStore, err := NewMessageStore()
	if err != nil {
		logger.Errorf("Failed to initialize message store: %v", err)
		return
	}
	defer messageStore.Close()

	// Start REST API server early so QR code web interface is available.
	// Port is configurable via WHATSAPP_BRIDGE_PORT so multiple bridge
	// instances can run on a single host (defaults to 8080).
	port := 8080
	if v := os.Getenv("WHATSAPP_BRIDGE_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			port = p
		}
	}
	startRESTServer(client, messageStore, port)

	// Setup event handling for messages and history sync
	client.AddEventHandler(func(evt interface{}) {
		switch v := evt.(type) {
		case *events.Message:
			// Process regular messages
			handleMessage(client, messageStore, v, logger)

		case *events.HistorySync:
			// Process history sync events
			handleHistorySync(client, messageStore, v, logger)

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")

		case *events.LoggedOut:
			handleLoggedOut(logger, func() bool {
				devices, err := container.GetAllDevices(context.Background())
				if err != nil {
					logger.Errorf("Checking the store after logout: %v", err)
					return false
				}
				return len(devices) == 0
			}, 10*time.Second)
			os.Exit(1)
		}
	})

	// Connect to WhatsApp
	if client.Store.ID == nil {
		// No ID stored, this is a new client, need to pair with phone
		qrChan, _ := client.GetQRChannel(context.Background())
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}

		if !runQRLoop(qrChan) {
			// systemd (Restart=always) starts the bridge again with fresh codes.
			logger.Errorf("No phone linked before the QR codes ran out; exiting for a restart with fresh codes")
			os.Exit(1)
		}
		fmt.Println("\nSuccessfully connected and authenticated!")
	} else {
		// Already logged in, just connect
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}

		// Update authentication state for already logged in users
		authMutex.Lock()
		currentQRCode = ""
		isAuthenticated = true
		authMutex.Unlock()
	}

	// Wait a moment for connection to stabilize
	time.Sleep(2 * time.Second)

	if !client.IsConnected() {
		logger.Errorf("Failed to establish stable connection")
		return
	}

	fmt.Println("\n✓ Connected to WhatsApp! Type 'help' for commands.")

	// Migrate any existing LID-based chats to phone-number JIDs
	messageStore.migrateLIDChats(client, logger)

	// Start message scheduler
	startScheduler(client, messageStore, logger)
	startWebhookOutbox(messageStore, logger)

	// Create a channel to keep the main goroutine alive
	exitChan := make(chan os.Signal, 1)
	signal.Notify(exitChan, syscall.SIGINT, syscall.SIGTERM)

	fmt.Println("REST server and scheduler are running. Press Ctrl+C to disconnect and exit.")

	// Wait for termination signal
	<-exitChan

	fmt.Println("Disconnecting...")
	// Disconnect client
	client.Disconnect()
}

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	// First, check if chat already exists in database with a name
	var existingName string
	err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	if err == nil && existingName != "" {
		// Chat exists with a name, use that
		logger.Infof("Using existing chat name for %s: %s", chatJID, existingName)
		return existingName
	}

	// Need to determine chat name
	var name string

	if jid.Server == "g.us" {
		// This is a group chat
		logger.Infof("Getting name for group: %s", chatJID)

		// Use conversation data if provided (from history sync)
		if conversation != nil {
			// Extract name from conversation if available
			// This uses type assertions to handle different possible types
			var displayName, convName *string
			// Try to extract the fields we care about regardless of the exact type
			v := reflect.ValueOf(conversation)
			if v.Kind() == reflect.Ptr && !v.IsNil() {
				v = v.Elem()

				// Try to find DisplayName field
				if displayNameField := v.FieldByName("DisplayName"); displayNameField.IsValid() && displayNameField.Kind() == reflect.Ptr && !displayNameField.IsNil() {
					dn := displayNameField.Elem().String()
					displayName = &dn
				}

				// Try to find Name field
				if nameField := v.FieldByName("Name"); nameField.IsValid() && nameField.Kind() == reflect.Ptr && !nameField.IsNil() {
					n := nameField.Elem().String()
					convName = &n
				}
			}

			// Use the name we found
			if displayName != nil && *displayName != "" {
				name = *displayName
			} else if convName != nil && *convName != "" {
				name = *convName
			}
		}

		// If we didn't get a name, try group info
		if name == "" {
			groupInfo, err := client.GetGroupInfo(context.Background(), jid)
			if err == nil && groupInfo.Name != "" {
				name = groupInfo.Name
			} else {
				// Fallback name for groups
				name = fmt.Sprintf("Group %s", jid.User)
			}
		}

		logger.Infof("Using group name: %s", name)
	} else {
		// This is an individual contact
		logger.Infof("Getting name for contact: %s", chatJID)

		// Just use contact info (full name)
		contact, err := client.Store.Contacts.GetContact(context.Background(), jid)
		if err == nil && contact.FullName != "" {
			name = contact.FullName
		} else if sender != "" {
			// Fallback to sender
			name = sender
		} else {
			// Last fallback to JID
			name = jid.User
		}

		logger.Infof("Using contact name: %s", name)
	}

	return name
}

// Handle history sync events
func handleHistorySync(client *whatsmeow.Client, messageStore *MessageStore, historySync *events.HistorySync, logger waLog.Logger) {
	fmt.Printf("Received history sync event with %d conversations\n", len(historySync.Data.Conversations))

	syncedCount := 0
	for _, conversation := range historySync.Data.Conversations {
		// Parse JID from the conversation
		if conversation.ID == nil {
			continue
		}

		rawChatJID := *conversation.ID

		// Try to parse the JID
		jid, err := types.ParseJID(rawChatJID)
		if err != nil {
			logger.Warnf("Failed to parse JID %s: %v", rawChatJID, err)
			continue
		}

		// Resolve LID JIDs to phone-number JIDs for consistent storage
		resolvedJID, chatJID := resolveLIDToPhone(client, jid, logger)

		// Get appropriate chat name by passing the history sync conversation directly
		name := GetChatName(client, messageStore, resolvedJID, chatJID, conversation, "", logger)

		// Process messages
		messages := conversation.Messages
		if len(messages) > 0 {
			// Update chat with latest message timestamp
			latestMsg := messages[0]
			if latestMsg == nil || latestMsg.Message == nil {
				continue
			}

			// Get timestamp from message info
			timestamp := time.Time{}
			if ts := latestMsg.Message.GetMessageTimestamp(); ts != 0 {
				timestamp = time.Unix(int64(ts), 0)
			} else {
				continue
			}

			messageStore.StoreChat(chatJID, name, timestamp)

			// Store messages
			for _, msg := range messages {
				if msg == nil || msg.Message == nil {
					continue
				}

				// Extract text content
				var content string
				if msg.Message.Message != nil {
					if conv := msg.Message.Message.GetConversation(); conv != "" {
						content = conv
					} else if ext := msg.Message.Message.GetExtendedTextMessage(); ext != nil {
						content = ext.GetText()
					}
				}

				// Extract media info
				var mediaType, filename, url string
				var mediaKey, fileSHA256, fileEncSHA256 []byte
				var fileLength uint64

				if msg.Message.Message != nil {
					mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength = extractMediaInfo(msg.Message.Message)
				}

				// Extract reply info
				var replyToID, replyToSender, replyToContent string
				if msg.Message.Message != nil {
					replyToID, replyToSender, replyToContent = extractReplyInfo(msg.Message.Message)
				}

				// Log the message content for debugging
				logger.Infof("Message content: %v, Media Type: %v", content, mediaType)

				// Skip messages with no content and no media
				if content == "" && mediaType == "" {
					continue
				}

				// Determine sender
				var sender string
				isFromMe := false
				if msg.Message.Key != nil {
					if msg.Message.Key.FromMe != nil {
						isFromMe = *msg.Message.Key.FromMe
					}
					if !isFromMe && msg.Message.Key.Participant != nil && *msg.Message.Key.Participant != "" {
						// Participant may be a LID JID string — try to resolve it
						participantJID, pErr := types.ParseJID(*msg.Message.Key.Participant)
						if pErr == nil && participantJID.Server == types.HiddenUserServer {
							resolved, _ := resolveLIDToPhone(client, participantJID, logger)
							sender = resolved.User
						} else {
							sender = *msg.Message.Key.Participant
						}
					} else if isFromMe {
						sender = client.Store.ID.User
					} else {
						sender = resolvedJID.User
					}
				} else {
					sender = resolvedJID.User
				}

				// Store message
				msgID := ""
				if msg.Message.Key != nil && msg.Message.Key.ID != nil {
					msgID = *msg.Message.Key.ID
				}

				// Get message timestamp
				timestamp := time.Time{}
				if ts := msg.Message.GetMessageTimestamp(); ts != 0 {
					timestamp = time.Unix(int64(ts), 0)
				} else {
					continue
				}

				err = messageStore.StoreMessage(
					msgID,
					chatJID,
					sender,
					content,
					timestamp,
					isFromMe,
					mediaType,
					filename,
					url,
					mediaKey,
					fileSHA256,
					fileEncSHA256,
					fileLength,
					replyToID,
					replyToSender,
					replyToContent,
				)
				if err != nil {
					logger.Warnf("Failed to store history message: %v", err)
				} else {
					syncedCount++
					// Log successful message storage
					if mediaType != "" {
						logger.Infof("Stored message: [%s] %s -> %s: [%s: %s] %s",
							timestamp.Format("2006-01-02 15:04:05"), sender, chatJID, mediaType, filename, content)
					} else {
						logger.Infof("Stored message: [%s] %s -> %s: %s",
							timestamp.Format("2006-01-02 15:04:05"), sender, chatJID, content)
					}
				}
			}
		}
	}

	fmt.Printf("History sync complete. Stored %d messages.\n", syncedCount)
}

// Request history sync from the server
func requestHistorySync(client *whatsmeow.Client) {
	if client == nil {
		fmt.Println("Client is not initialized. Cannot request history sync.")
		return
	}

	if !client.IsConnected() {
		fmt.Println("Client is not connected. Please ensure you are connected to WhatsApp first.")
		return
	}

	if client.Store.ID == nil {
		fmt.Println("Client is not logged in. Please scan the QR code first.")
		return
	}

	// Build and send a history sync request
	historyMsg := client.BuildHistorySyncRequest(nil, 100)
	if historyMsg == nil {
		fmt.Println("Failed to build history sync request.")
		return
	}

	_, err := client.SendMessage(context.Background(), types.JID{
		Server: "s.whatsapp.net",
		User:   "status",
	}, historyMsg)

	if err != nil {
		fmt.Printf("Failed to request history sync: %v\n", err)
	} else {
		fmt.Println("History sync requested. Waiting for server response...")
	}
}

// analyzeOggOpus tries to extract duration and generate a simple waveform from an Ogg Opus file
func analyzeOggOpus(data []byte) (duration uint32, waveform []byte, err error) {
	// Try to detect if this is a valid Ogg file by checking for the "OggS" signature
	// at the beginning of the file
	if len(data) < 4 || string(data[0:4]) != "OggS" {
		return 0, nil, fmt.Errorf("not a valid Ogg file (missing OggS signature)")
	}

	// Parse Ogg pages to find the last page with a valid granule position
	var lastGranule uint64
	var sampleRate uint32 = 48000 // Default Opus sample rate
	var preSkip uint16 = 0
	var foundOpusHead bool

	// Scan through the file looking for Ogg pages
	for i := 0; i < len(data); {
		// Check if we have enough data to read Ogg page header
		if i+27 >= len(data) {
			break
		}

		// Verify Ogg page signature
		if string(data[i:i+4]) != "OggS" {
			// Skip until next potential page
			i++
			continue
		}

		// Extract header fields
		granulePos := binary.LittleEndian.Uint64(data[i+6 : i+14])
		pageSeqNum := binary.LittleEndian.Uint32(data[i+18 : i+22])
		numSegments := int(data[i+26])

		// Extract segment table
		if i+27+numSegments >= len(data) {
			break
		}
		segmentTable := data[i+27 : i+27+numSegments]

		// Calculate page size
		pageSize := 27 + numSegments
		for _, segLen := range segmentTable {
			pageSize += int(segLen)
		}

		// Check if we're looking at an OpusHead packet (should be in first few pages)
		if !foundOpusHead && pageSeqNum <= 1 {
			// Look for "OpusHead" marker in this page
			pageData := data[i : i+pageSize]
			headPos := bytes.Index(pageData, []byte("OpusHead"))
			if headPos >= 0 && headPos+12 < len(pageData) {
				// Found OpusHead, extract sample rate and pre-skip
				// OpusHead format: Magic(8) + Version(1) + Channels(1) + PreSkip(2) + SampleRate(4) + ...
				headPos += 8 // Skip "OpusHead" marker
				// PreSkip is 2 bytes at offset 10
				if headPos+12 <= len(pageData) {
					preSkip = binary.LittleEndian.Uint16(pageData[headPos+10 : headPos+12])
					sampleRate = binary.LittleEndian.Uint32(pageData[headPos+12 : headPos+16])
					foundOpusHead = true
					fmt.Printf("Found OpusHead: sampleRate=%d, preSkip=%d\n", sampleRate, preSkip)
				}
			}
		}

		// Keep track of last valid granule position
		if granulePos != 0 {
			lastGranule = granulePos
		}

		// Move to next page
		i += pageSize
	}

	if !foundOpusHead {
		fmt.Println("Warning: OpusHead not found, using default values")
	}

	// Calculate duration based on granule position
	if lastGranule > 0 {
		// Formula for duration: (lastGranule - preSkip) / sampleRate
		durationSeconds := float64(lastGranule-uint64(preSkip)) / float64(sampleRate)
		duration = uint32(math.Ceil(durationSeconds))
		fmt.Printf("Calculated Opus duration from granule: %f seconds (lastGranule=%d)\n",
			durationSeconds, lastGranule)
	} else {
		// Fallback to rough estimation if granule position not found
		fmt.Println("Warning: No valid granule position found, using estimation")
		durationEstimate := float64(len(data)) / 2000.0 // Very rough approximation
		duration = uint32(durationEstimate)
	}

	// Make sure we have a reasonable duration (at least 1 second, at most 300 seconds)
	if duration < 1 {
		duration = 1
	} else if duration > 300 {
		duration = 300
	}

	// Generate waveform
	waveform = placeholderWaveform(duration)

	fmt.Printf("Ogg Opus analysis: size=%d bytes, calculated duration=%d sec, waveform=%d bytes\n",
		len(data), duration, len(waveform))

	return duration, waveform, nil
}

// min returns the smaller of x or y
func min(x, y int) int {
	if x < y {
		return x
	}
	return y
}

// placeholderWaveform generates a synthetic waveform for WhatsApp voice messages
// that appears natural with some variability based on the duration
func placeholderWaveform(duration uint32) []byte {
	// WhatsApp expects a 64-byte waveform for voice messages
	const waveformLength = 64
	waveform := make([]byte, waveformLength)

	// Seed the random number generator for consistent results with the same duration
	rand.Seed(int64(duration))

	// Create a more natural looking waveform with some patterns and variability
	// rather than completely random values

	// Base amplitude and frequency - longer messages get faster frequency
	baseAmplitude := 35.0
	frequencyFactor := float64(min(int(duration), 120)) / 30.0

	for i := range waveform {
		// Position in the waveform (normalized 0-1)
		pos := float64(i) / float64(waveformLength)

		// Create a wave pattern with some randomness
		// Use multiple sine waves of different frequencies for more natural look
		val := baseAmplitude * math.Sin(pos*math.Pi*frequencyFactor*8)
		val += (baseAmplitude / 2) * math.Sin(pos*math.Pi*frequencyFactor*16)

		// Add some randomness to make it look more natural
		val += (rand.Float64() - 0.5) * 15

		// Add some fade-in and fade-out effects
		fadeInOut := math.Sin(pos * math.Pi)
		val = val * (0.7 + 0.3*fadeInOut)

		// Center around 50 (typical voice baseline)
		val = val + 50

		// Ensure values stay within WhatsApp's expected range (0-100)
		if val < 0 {
			val = 0
		} else if val > 100 {
			val = 100
		}

		waveform[i] = byte(val)
	}

	return waveform
}

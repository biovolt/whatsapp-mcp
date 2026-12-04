package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Sender delivers a text message to a WhatsApp recipient (digits only) and
// looks up whether a number has WhatsApp.
type Sender interface {
	Send(ctx context.Context, recipient, message string) error
	Check(ctx context.Context, phone string) (onWhatsApp bool, err error)
}

// Bridge talks to the whatsapp-bridge REST API.
type Bridge struct {
	baseURL string
	client  *http.Client
}

func NewBridge(baseURL string, timeout time.Duration) *Bridge {
	return &Bridge{baseURL: strings.TrimRight(baseURL, "/"), client: &http.Client{Timeout: timeout}}
}

type bridgeSendRequest struct {
	Recipient string `json:"recipient"`
	Message   string `json:"message"`
}

type bridgeSendResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// Send posts to /api/send. The bridge answers HTTP 500 with success=false on failure.
func (b *Bridge) Send(ctx context.Context, recipient, message string) error {
	body, err := json.Marshal(bridgeSendRequest{Recipient: recipient, Message: message})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+"/api/send", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("bridge request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return fmt.Errorf("bridge response: %w", err)
	}
	var out bridgeSendResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("bridge status %d: unreadable reply", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK || !out.Success {
		return fmt.Errorf("bridge status %d: %s", resp.StatusCode, out.Message)
	}
	return nil
}

type bridgeCheckResponse struct {
	OnWhatsApp *bool  `json:"on_whatsapp"`
	Error      string `json:"error"`
}

// Check asks /api/check-number whether phone (digits only) is on WhatsApp.
func (b *Bridge) Check(ctx context.Context, phone string) (bool, error) {
	body, err := json.Marshal(map[string]string{"phone": phone})
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+"/api/check-number", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("bridge request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return false, fmt.Errorf("bridge response: %w", err)
	}
	var out bridgeCheckResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return false, fmt.Errorf("bridge status %d: unreadable reply", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK || out.OnWhatsApp == nil {
		return false, fmt.Errorf("bridge status %d: %s", resp.StatusCode, out.Error)
	}
	return *out.OnWhatsApp, nil
}

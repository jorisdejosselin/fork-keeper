package keeper

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// Ntfy publishes alerts to one topic of an ntfy server.
type Ntfy struct {
	URL, Topic, Token string
	HTTP              *http.Client
}

// Alert is one notification. Click is the page it opens.
type Alert struct {
	Title, Text, Click string
	Tags               []string // ntfy emoji short codes
}

func (n *Ntfy) Send(ctx context.Context, a Alert) error {
	// JSON publishing goes to the server's root, with the topic in the body.
	body, err := json.Marshal(struct {
		Topic   string   `json:"topic"`
		Title   string   `json:"title,omitempty"`
		Message string   `json:"message"`
		Click   string   `json:"click,omitempty"`
		Tags    []string `json:"tags,omitempty"`
	}{n.Topic, a.Title, a.Text, a.Click, a.Tags})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", n.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+n.Token)
	res, err := n.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("ntfy: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("ntfy: %d %s", res.StatusCode, b)
	}
	return nil
}

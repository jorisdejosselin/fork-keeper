package keeper

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Telegram sends alerts through a bot to one chat.
type Telegram struct {
	Token, Chat string
	API         string // https://api.telegram.org
	HTTP        *http.Client
}

func (t *Telegram) Send(ctx context.Context, text string) error {
	form := url.Values{"chat_id": {t.Chat}, "text": {text}, "disable_web_page_preview": {"true"}}
	req, err := http.NewRequestWithContext(ctx, "POST", t.API+"/bot"+t.Token+"/sendMessage", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := t.HTTP.Do(req)
	if err != nil {
		// The URL holds the bot token: never pass the client error on as is.
		return fmt.Errorf("telegram: request failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("telegram: %d %s", res.StatusCode, b)
	}
	return nil
}

package huginn

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var interactionID = regexp.MustCompile("^[a-zA-Z0-9_-]{1,128}$")

func (b *Bridge) destination() string {
	return strings.Join([]string{b.URL, b.Channel, b.Chat, b.Account}, "\x00")
}

func (b *Bridge) Ask(ctx context.Context, id, resident, prompt string, options []string, ttl int) error {
	if !b.Enabled(resident) || b.Account == "" {
		return unavailable
	}
	approval := strings.HasPrefix(id, "A-")
	if !approval && !strings.HasPrefix(id, "Q-") {
		return unavailable
	}
	found := false
	for _, need := range b.Hub.NeedsYou(time.Now()) {
		if need.ID == id && need.From == resident {
			if approval {
				prompt = fmt.Sprintf("Approval %s for resident %s\n%s", id, resident, need.Text)
			}
			found = true
			break
		}
	}
	if !found {
		return unavailable
	}
	if approval {
		options = []string{"approve", "deny"}
	}
	body := map[string]any{"account": b.Account, "channel": b.Channel, "chat": b.Chat, "kind": "ask_user", "prompt": prompt, "free_text": len(options) == 0}
	if ttl > 0 {
		body["expires_in_s"] = min(ttl, 7*86400)
	}
	if len(options) > 0 {
		choices := make([]map[string]string, len(options))
		for i, v := range options {
			choices[i] = map[string]string{"label": v, "value": v}
		}
		body["kind"] = "options"
		body["choices"] = choices
	}
	resp, err := b.request(ctx, "interactions", "interaction:"+resident+":"+id, body)
	if err != nil || !interactionID.MatchString(resp.ID) {
		return unavailable
	}
	var confirmed bool
	err = b.DB.QueryRowContext(ctx, `INSERT INTO huginn_interactions(local_id,remote_id,resident,destination)
 VALUES(?,?,?,?) ON CONFLICT(local_id) DO UPDATE SET remote_id=excluded.remote_id
 WHERE remote_id=excluded.remote_id AND resident=excluded.resident AND destination=excluded.destination
 RETURNING 1`, id, resp.ID, resident, b.destination()).Scan(&confirmed)
	if err != nil || !confirmed {
		return unavailable
	}
	return nil
}

func (b *Bridge) Poll(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := b.pollInteractions(ctx); err != nil && ctx.Err() == nil {
				b.Log.Warn("poll Huginn interactions", "err", err)
			}
		}
	}
}

func (b *Bridge) pollInteractions(ctx context.Context) error {
	rows, err := b.DB.QueryContext(ctx, "SELECT local_id,remote_id,resident FROM huginn_interactions WHERE destination=?", b.destination())
	if err != nil {
		return err
	}
	defer rows.Close()
	type link struct{ local, remote, resident string }
	var links []link
	for rows.Next() {
		var l link
		if err := rows.Scan(&l.local, &l.remote, &l.resident); err != nil {
			return err
		}
		links = append(links, l)
	}
	if err := rows.Err(); err != nil || len(links) == 0 {
		return err
	}
	pending := map[string]string{}
	for _, need := range b.Hub.NeedsYou(time.Now()) {
		pending[need.ID] = need.From
	}
	for _, l := range links {
		if !b.Enabled(l.resident) || !interactionID.MatchString(l.remote) {
			continue
		}
		if pending[l.local] == l.resident {
			if _, err := b.Hub.Resident(l.resident); err != nil {
				continue
			}
			resp, err := b.request(ctx, "interactions/"+l.remote, "", nil)
			if err != nil || resp.ID != l.remote {
				continue
			}
			switch resp.Status {
			case "resolved":
				value := resp.Response.Value
				if strings.HasPrefix(l.local, "A-") {
					if value != "approve" && value != "deny" {
						continue
					}
					_, err = b.Hub.DecideApproval(l.local, value, time.Now())
				} else if strings.HasPrefix(l.local, "Q-") {
					if value == "" {
						value = resp.Response.Text
					}
					_, err = b.Hub.AnswerQuestion(l.local, value)
				} else {
					continue
				}
				if err != nil {
					b.Log.Warn("apply Huginn response", "id", l.local)
					continue
				}
			case "cancelled", "expired":
			default:
				continue
			}
		}
		if _, err := b.DB.ExecContext(ctx, "DELETE FROM huginn_interactions WHERE local_id=? AND remote_id=?", l.local, l.remote); err != nil {
			return fmt.Errorf("close interaction: %w", err)
		}
	}
	return nil
}

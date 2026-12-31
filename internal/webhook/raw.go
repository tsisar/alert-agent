package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/tsisar/alert-agent/internal/model"
	"github.com/tsisar/extended-log-go/log"
)

func (j job) webhookJSON() (json.RawMessage, error) {
	if len(j.raw) > 0 {
		return j.raw, nil
	}
	return json.Marshal(j.payload)
}

// Mixed notifications must not reintroduce resolved or suppressed alerts via
// group text. Preserve sender-specific fields and number precision per alert.
func filteredWebhook(raw []byte, p *model.WebhookPayload, indices []int) []byte {
	var original struct {
		Alerts []json.RawMessage `json:"alerts"`
	}
	if json.Unmarshal(raw, &original) != nil || len(original.Alerts) != len(p.Alerts) {
		return nil
	}
	out := struct {
		*model.WebhookPayload
		Alerts []json.RawMessage `json:"alerts"`
	}{WebhookPayload: p}
	for _, i := range indices {
		out.Alerts = append(out.Alerts, original.Alerts[i])
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return data
}

// Keep trigger values visibly distinct from freshly verified observations.
// The attachment preserves the full input, even for long notification groups.
func alertText(p *model.WebhookPayload, measured string) string {
	var b strings.Builder
	if measured != "" {
		fmt.Fprintf(&b, "Verified measurement\n%s\n\n", measured)
	}
	b.WriteString("Original Grafana alert · values at notification time\n")
	var body strings.Builder
	if p.Title != "" {
		fmt.Fprintln(&body, p.Title)
	} else if name := p.CommonLabels["alertname"]; name != "" {
		fmt.Fprintln(&body, name)
	}
	if strings.TrimSpace(p.Message) != "" {
		body.WriteString(p.Message)
	} else {
		for _, a := range p.Alerts {
			if body.Len() > 2500 {
				break
			}
			fmt.Fprintln(&body, a.Status)
			writeFields(&body, a.Labels)
			if !a.StartsAt.IsZero() {
				fmt.Fprintln(&body, a.StartsAt.UTC().Format(time.RFC3339))
			}
			if len(a.Values) > 0 {
				writeFields(&body, a.Values)
			} else if a.ValueString != "" {
				fmt.Fprintln(&body, a.ValueString)
			}
			if len(a.Annotations) > 0 {
				writeFields(&body, a.Annotations)
			}
		}
	}
	// Treat the webhook as data, including channel mentions and Markdown.
	text := strings.NewReplacer("`", "'", "<!", "‹!", "<@", "‹@", "<#", "‹#", "\\", "\\\\").Replace(strings.TrimSpace(body.String()))
	if len(text) > 2500 {
		text = strings.ToValidUTF8(text[:2500], "") + "…"
	}
	b.WriteString("```\n" + text + "\n```")
	return b.String()
}

func writeFields[V string | float64](b *strings.Builder, fields map[string]V) {
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		fmt.Fprintf(b, "%s=%v\n", key, fields[key])
	}
}

func (h *Handler) sendRawAlert(ctx context.Context, j job, measured string, images [][]byte) error {
	raw, err := j.webhookJSON()
	if err != nil {
		return err
	}
	var doc bytes.Buffer
	if err := json.Indent(&doc, raw, "", "  "); err != nil {
		return err
	}
	msg := alertText(j.payload, measured)
	var failed []error
	for _, t := range channelTargets(j.scenario.Channels, h.defaultChannels) {
		n := h.notifiers[t.name]
		if n == nil || t.dest == "" {
			continue
		}
		msgErr := n.SendMessage(ctx, t.dest, msg)
		docErr := n.SendDocument(ctx, t.dest, doc.Bytes(), "grafana-alert.json", "")
		if msgErr != nil || docErr != nil {
			log.Errorf("[notify] %s raw alert: message=%v document=%v", t.name, msgErr, docErr)
			if msgErr != nil && docErr != nil {
				failed = append(failed, fmt.Errorf("send %s raw alert: %w", t.name, errors.Join(msgErr, docErr)))
			}
		}
		if j.scenario.SendImages {
			sendImages(ctx, n, t.name, t.dest, images)
		}
	}
	return errors.Join(failed...)
}

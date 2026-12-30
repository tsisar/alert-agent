package model

import (
	"strings"
	"time"
)

// WebhookPayload represents the Grafana Alertmanager webhook JSON body.
// https://grafana.com/docs/grafana/latest/alerting/configure-notifications/manage-contact-points/integrations/webhook-notifier/
type WebhookPayload struct {
	Receiver          string            `json:"receiver"`
	Status            string            `json:"status"`
	Alerts            []Alert           `json:"alerts"`
	GroupLabels       map[string]string `json:"groupLabels"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	ExternalURL       string            `json:"externalURL"`
	Version           string            `json:"version"`
	GroupKey          string            `json:"groupKey"`
	TruncatedAlerts   int               `json:"truncatedAlerts"`
	OrgID             int               `json:"orgId"`
	Title             string            `json:"title"`
	State             string            `json:"state"`
	Message           string            `json:"message"`
}

type Alert struct {
	Status       string             `json:"status"`
	Labels       map[string]string  `json:"labels"`
	Annotations  map[string]string  `json:"annotations"`
	StartsAt     time.Time          `json:"startsAt"`
	EndsAt       time.Time          `json:"endsAt"`
	GeneratorURL string             `json:"generatorURL"`
	Fingerprint  string             `json:"fingerprint"`
	SilenceURL   string             `json:"silenceURL"`
	DashboardURL string             `json:"dashboardURL"`
	PanelURL     string             `json:"panelURL"`
	ImageURL     string             `json:"imageURL"`
	Values       map[string]float64 `json:"values"`
	ValueString  string             `json:"valueString"`
	OrgID        int                `json:"orgId"`
}

// StateReason reports a reason shared by the group. Never apply one alert's
// reason to other alerts in a mixed notification.
func (p *WebhookPayload) StateReason() string {
	if reason := p.CommonAnnotations["grafana_state_reason"]; reason != "" {
		return reason
	}
	if len(p.Alerts) == 0 {
		return ""
	}
	reason := p.Alerts[0].Annotations["grafana_state_reason"]
	for _, a := range p.Alerts[1:] {
		if !strings.EqualFold(reason, a.Annotations["grafana_state_reason"]) {
			return ""
		}
	}
	return reason
}

func (p *WebhookPayload) Paused() bool {
	return strings.EqualFold(p.State, "paused") || strings.EqualFold(p.StateReason(), "paused")
}

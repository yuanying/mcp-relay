package relay

import (
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

type googlePrompt struct {
	ResultType   string `json:"resultType"`
	RequestState string `json:"requestState"`
	Inputs       map[string]struct {
		Method string `json:"method"`
		Params struct {
			Mode    json.RawMessage `json:"mode"`
			Message string          `json:"message"`
			Schema  struct {
				Type       string   `json:"type"`
				Required   []string `json:"required"`
				Properties map[string]struct {
					Type  string   `json:"type"`
					Title string   `json:"title"`
					Enum  []string `json:"enum"`
				} `json:"properties"`
			} `json:"requestedSchema"`
		} `json:"params"`
	} `json:"inputRequests"`
}

var googleChoice = map[string]string{"once": "ALLOW_ONCE", "always": "ALLOW_TOOL_ALWAYS", "deny": "DENY_ONCE"}

type approvalRequest struct {
	ID        string            `json:"id"`
	Source    map[string]string `json:"source"`
	Requested time.Time         `json:"requested_at"`
	Expires   time.Time         `json:"expires_at"`
	Title     string            `json:"title"`
	Summary   string            `json:"summary"`
	Question  string            `json:"question"`
	Fields    []approvalField   `json:"fields"`
	Effect    string            `json:"effect"`
	Choices   []string          `json:"choices"`
	Always    map[string]string `json:"always"`
}

type approvalField struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

func approvalID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (p googlePrompt) request(server string, call toolParams, now time.Time) *approvalRequest {
	u, err := url.Parse(server)
	if err != nil {
		return nil
	}
	service := map[string]string{"gmailmcp.googleapis.com": "Gmail", "calendarmcp.googleapis.com": "Google Calendar"}[strings.ToLower(u.Hostname())]
	input := p.Inputs["approval_choice"]
	form := input.Params
	schema := form.Schema
	field := schema.Properties["approval_choice"]
	if service == "" || strings.TrimSpace(call.Name) == "" || p.ResultType != "input_required" || strings.TrimSpace(p.RequestState) == "" || len(p.Inputs) != 1 {
		return nil
	}
	var mode string
	if form.Mode != nil && (json.Unmarshal(form.Mode, &mode) != nil || mode != "form") {
		return nil
	}
	if input.Method != "elicitation/create" ||
		strings.TrimSpace(form.Message) == "" || schema.Type != "object" || !slices.Equal(schema.Required, []string{"approval_choice"}) ||
		len(schema.Properties) != 1 || field.Type != "string" || strings.TrimSpace(field.Title) == "" ||
		!slices.Contains(field.Enum, googleChoice["once"]) || !slices.Contains(field.Enum, googleChoice["deny"]) {
		return nil
	}
	var args map[string]json.RawMessage
	if jsonv2.Unmarshal(call.Arguments, &args) != nil {
		return nil
	}
	r := &approvalRequest{
		ID: approvalID(), Source: map[string]string{"kind": "house-tool", "name": service, "asker": "Google"},
		Requested: now, Expires: now.Add(7 * 24 * time.Hour), Question: field.Title,
		Title:   call.Name,
		Fields:  make([]approvalField, 0, len(args)+1),
		Effect:  effect(service, call.Name),
		Choices: []string{"once", "deny"}, Always: map[string]string{"unavailable": "Google は今回、この道具をいつも許す選択肢を示していません。"},
	}
	if slices.Contains(field.Enum, googleChoice["always"]) {
		r.Choices = []string{"once", "always", "deny"}
		r.Always = map[string]string{"scope": "同じ Google アカウントと OAuth クライアントで「" + call.Name + "」を使える他の住人にも、別の宛先や対象にも効きます。"}
	}
	for _, key := range slices.Sorted(maps.Keys(args)) {
		if strings.TrimSpace(key) == "" {
			return nil
		}
		field := argumentField(key, args[key])
		if (key == "summary" || key == "subject") && field.Label != key {
			r.Title = field.Value
		}
		r.Fields = append(r.Fields, field)
	}
	preview := plainPreview(form.Message)
	if first, rest, _ := strings.Cut(preview, "\n"); strings.TrimSpace(first) == r.Title {
		preview = strings.TrimSpace(rest)
	}
	if preview != "" {
		r.Summary = preview
		r.Fields = append([]approvalField{{"Google", preview}}, r.Fields...)
	} else {
		r.Summary = r.Effect
	}
	return r
}

var previewMarkup = regexp.MustCompile("(?m)^#{1,6} +|\\*\\*([^*\\n]+)\\*\\*|`([^`\\n]+)`")

func plainPreview(message string) string {
	return strings.TrimSpace(previewMarkup.ReplaceAllString(message, "$1$2"))
}

var argumentLabels = map[string]string{
	"summary": "件名", "subject": "件名", "calendarId": "カレンダー", "eventId": "予定 ID",
	"start": "開始", "startTime": "開始", "end": "終了", "endTime": "終了", "timeZone": "タイムゾーン",
	"location": "場所", "description": "説明", "body": "本文", "htmlBody": "本文（HTML）",
	"draftId": "下書き ID", "messageId": "メール ID", "threadId": "スレッド ID",
	"attendees": "参加者", "attendeeEmails": "参加者", "to": "宛先", "cc": "CC", "bcc": "BCC",
}

func argumentField(key string, raw json.RawMessage) approvalField {
	fallback := approvalField{key, string(raw)}
	label, known := argumentLabels[key]
	if !known {
		return fallback
	}
	switch key {
	case "attendees", "attendeeEmails", "to", "cc", "bcc":
		var addresses []string
		if json.Unmarshal(raw, &addresses) != nil {
			if key != "attendees" {
				return fallback
			}
			addresses = nil
			var attendees []struct {
				Email string `json:"email"`
			}
			if jsonv2.Unmarshal(raw, &attendees, jsonv2.RejectUnknownMembers(true)) != nil {
				return fallback
			}
			for _, person := range attendees {
				addresses = append(addresses, person.Email)
			}
		}
		if len(addresses) == 0 {
			return fallback
		}
		for _, address := range addresses {
			if strings.TrimSpace(address) == "" {
				return fallback
			}
		}
		return approvalField{label, strings.Join(addresses, "、")}
	default:
		var value string
		if json.Unmarshal(raw, &value) != nil || strings.TrimSpace(value) == "" {
			return fallback
		}
		return approvalField{label, value}
	}
}

func effect(service, name string) string {
	action := map[string]string{
		"create_event":  "予定を作成します。参加者を指定すると招待が届くことがあります。",
		"update_event":  "予定を変更します。参加者に変更が届くことがあります。",
		"delete_event":  "予定を削除します。",
		"send_message":  "メールを送信します。",
		"trash_message": "メールをゴミ箱に移します。",
		"trash_thread":  "スレッド全体をゴミ箱に移します。",
	}[name]
	if action == "" {
		action = "表示した内容で道具を実行します。"
	}
	return "許すと、" + service + "（" + name + "）で" + action
}

func (u *OAuth) savePrompt(call toolParams, loginID string, raw json.RawMessage) (toolReply, *upstreamFailure) {
	var prompt googlePrompt
	if jsonv2.Unmarshal(raw, &prompt) != nil {
		return toolReply{}, &upstreamFailure{reason: inputRequired}
	}
	req := prompt.request(u.config.URL, call, u.now().UTC())
	if req == nil {
		return toolReply{}, &upstreamFailure{reason: inputRequired}
	}
	data, err := json.Marshal(req)
	if err != nil || len(data) > maxResponse {
		return toolReply{}, &upstreamFailure{reason: tooLarge}
	}
	a := approval{Request: req, Call: call, RequestState: prompt.RequestState, LoginID: loginID, State: approvalState{ID: req.ID, Status: "pending"}}
	if err := u.saveApproval(a); err != nil {
		return toolReply{}, &upstreamFailure{reason: "storage"}
	}
	return toolReply{data: data, pending: true}, nil
}

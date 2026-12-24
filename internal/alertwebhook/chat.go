package alertwebhook

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/eutelic/runnerhub/internal/store"
)

// Slack and Discord reject a whole message when one part is too long, so every
// part is cut below its service's limit after escaping.
const (
	chatTitleLimit = 250
	chatFieldLimit = 500
	// Slack allows 3000 characters in a section, Discord 6000 in an embed.
	chatDetailLimit = 2000
	chatLinkLimit   = 500
	chatPoolsShown  = 10
)

type slackMessage struct {
	Text   string       `json:"text"` // the notification preview
	Blocks []slackBlock `json:"blocks"`
}

type slackBlock struct {
	Type   string      `json:"type"`
	Text   *slackText  `json:"text,omitempty"`
	Fields []slackText `json:"fields,omitempty"`
}

type slackText struct {
	Type string `json:"type"`
	Text string `json:"text"`
	// Verbatim stops Slack from linking names and URLs it finds in the text.
	Verbatim bool `json:"verbatim"`
}

type discordMessage struct {
	Embeds          []discordEmbed  `json:"embeds"`
	AllowedMentions discordMentions `json:"allowed_mentions"`
}

// discordMentions with an empty, non-null list means that nobody is pinged.
type discordMentions struct {
	Parse []string `json:"parse"`
}

type discordEmbed struct {
	Title       string         `json:"title"`
	Description string         `json:"description,omitempty"`
	Color       int            `json:"color"`
	Fields      []discordField `json:"fields,omitempty"`
	Timestamp   string         `json:"timestamp"`
}

type discordField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline"`
}

func slackBody(d store.FleetAlertDelivery, link string) slackMessage {
	text := func(s string) *slackText { return &slackText{Type: "mrkdwn", Text: s, Verbatim: true} }
	title := escape(chatTitle(d), chatTitleLimit, slackRune)
	summary := "*" + title + "*"
	if d.Alert.Detail != "" {
		summary += "\n" + escape(d.Alert.Detail, chatDetailLimit, slackRune)
	}
	msg := slackMessage{Text: title, Blocks: []slackBlock{{Type: "section", Text: text(summary)}}}
	var fields []slackText
	for _, f := range chatFields(d) {
		fields = append(fields, *text("*" + f[0] + "*\n" + escape(f[1], chatFieldLimit, slackRune)))
	}
	if len(fields) > 0 { // Slack rejects an empty list
		msg.Blocks = append(msg.Blocks, slackBlock{Type: "section", Fields: fields})
	}
	if link = chatLink(link); link != "" {
		msg.Blocks = append(msg.Blocks, slackBlock{Type: "section", Text: text("<" + strings.ReplaceAll(link, "&", "&amp;") + "|Open RunnerHub>")})
	}
	return msg
}

func discordBody(d store.FleetAlertDelivery, link string) discordMessage {
	embed := discordEmbed{Title: escape(chatTitle(d), chatTitleLimit, discordRune), Description: escape(d.Alert.Detail, chatDetailLimit, discordRune),
		Color: chatColor(d), Timestamp: d.CreatedAt.UTC().Format(time.RFC3339)}
	for _, f := range chatFields(d) {
		embed.Fields = append(embed.Fields, discordField{Name: f[0], Value: escape(f[1], chatFieldLimit, discordRune), Inline: true})
	}
	// In the text, not the embed's url: Discord drops the message if it does not
	// like that one, for example for a host name without a dot.
	if link = chatLink(link); link != "" {
		embed.Description = strings.TrimPrefix(embed.Description+"\n\n[Open RunnerHub]("+link+")", "\n\n")
	}
	return discordMessage{Embeds: []discordEmbed{embed}, AllowedMentions: discordMentions{Parse: []string{}}}
}

func chatTitle(d store.FleetAlertDelivery) string {
	title := strings.Join(strings.Fields(d.Alert.Title), " ")
	switch d.Event {
	case store.FleetAlertEventResolve:
		return "Resolved: " + title
	case store.FleetAlertEventTest:
		return title
	}
	return severityLabel(d.Alert.Severity) + ": " + title
}

func severityLabel(severity string) string {
	if SeverityRank(severity) >= SeverityRank("critical") {
		return "Critical"
	}
	return "Warning"
}

func chatColor(d store.FleetAlertDelivery) int {
	switch {
	case d.Event == store.FleetAlertEventResolve:
		return 0x2DA44E
	case d.Event == store.FleetAlertEventTest:
		return 0x2F81F7
	case d.Alert.Severity == "critical":
		return 0xCF222E
	}
	return 0xD29922
}

// chatFields returns the name and value of each field; no value is empty, which
// Discord would reject.
func chatFields(d store.FleetAlertDelivery) [][2]string {
	if d.Event == store.FleetAlertEventTest {
		return nil
	}
	a := d.Alert
	var out [][2]string
	add := func(name, value string) {
		if strings.TrimSpace(value) != "" {
			out = append(out, [2]string{name, value})
		}
	}
	add("Severity", severityLabel(a.Severity))
	add("Kind", a.Cause)
	affected := a.AffectedName
	if affected == "" {
		affected = a.AffectedID
	}
	switch a.AffectedType {
	case "host":
		add("Host", affected)
	case "pool":
		add("Pool", affected)
	}
	if total := len(a.AffectedPools); total > 0 {
		var names []string
		for _, p := range a.AffectedPools[:min(total, chatPoolsShown)] {
			names = append(names, p.Name)
		}
		list := strings.Join(names, ", ")
		if total > len(names) {
			list += fmt.Sprintf(" and %d more", total-len(names))
		}
		add(fmt.Sprintf("Pools (%d)", total), list)
	}
	add("Repository", a.Repository)
	if !a.FirstSeenAt.IsZero() {
		add("First seen", a.FirstSeenAt.UTC().Format("2006-01-02 15:04 UTC"))
	}
	return out
}

// chatLink makes the configured dashboard URL safe inside a link of either
// service, or drops it if it is not a web address.
func chatLink(link string) string {
	if !strings.HasPrefix(link, "https://") && !strings.HasPrefix(link, "http://") {
		return ""
	}
	link = strings.NewReplacer("<", "%3C", ">", "%3E", "|", "%7C", "(", "%28", ")", "%29", " ", "%20", "\n", "", "\r", "").Replace(link)
	if len(link) > chatLinkLimit {
		return ""
	}
	return link
}

// encoder escapes one rune, given its neighbours; those are 0 at either end.
type encoder func(prev, r, next rune) string

// escape encodes s rune by rune, cutting it so that the result has at most
// limit UTF-16 units and never ends inside an escape sequence.
func escape(s string, limit int, encode encoder) string {
	const more = "…"
	var out strings.Builder
	size, fits := 0, 0 // fits is the length of out that leaves room for more
	runes := []rune(strings.TrimSpace(s))
	for i, r := range runes {
		var prev, next rune
		if i > 0 {
			prev = runes[i-1]
		}
		if i+1 < len(runes) {
			next = runes[i+1]
		}
		part := encode(prev, r, next)
		for _, p := range part {
			size += utf16.RuneLen(p)
		}
		if size > limit {
			return out.String()[:fits] + more
		}
		out.WriteString(part)
		if size < limit {
			fits = out.Len()
		}
	}
	return out.String()
}

// noPing follows every @ so that no service sees @everyone, @here or @channel,
// even one that only imitates Slack's or Discord's webhooks.
const noPing = "@\u200b"

// slackLookalikes replace characters that format text, for which Slack has no
// escape.
var slackLookalikes = map[rune]string{'*': "\u2217", '_': "\uff3f", '~': "\u223c", '`': "\u02cb"}

// slackRune escapes what Slack reads as control sequences, such as <!here>, and
// as formatting.
func slackRune(prev, r, next rune) string {
	switch r {
	case '&':
		return "&amp;"
	case '<':
		return "&lt;"
	case '>':
		return "&gt;"
	case '@':
		return noPing
	case '*', '_', '~', '`':
		// Inside a word they do not format, so names like build_1 can still be
		// copied from the message.
		if r == '`' || !wordRune(prev) || !wordRune(next) {
			return slackLookalikes[r]
		}
	}
	return string(r)
}

func wordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// discordRune escapes Markdown, and with it mentions such as <@&1>. Escaping the
// colon of a URL stops Discord from making it a link.
func discordRune(_, r, next rune) string {
	if r == '@' {
		return noPing
	}
	if strings.ContainsRune("\\*_~`|[]()<>#", r) || r == ':' && next == '/' {
		return "\\" + string(r)
	}
	return string(r)
}

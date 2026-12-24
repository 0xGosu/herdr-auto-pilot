package domain

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ChatMessage is one message in a chat channel (`hap chat`).
type ChatMessage struct {
	// Seq is this MACHINE's reading cursor: assigned by the local chat log when
	// the message is stored, so the same message has a different one elsewhere.
	Seq int64
	// ID identifies the message on every machine. The log drops a second copy.
	ID      string
	Channel string // normalized, without the leading '#'
	// Agent, Machine and NodeID say who posted it. An agent name is unique only
	// per machine, which is why a sender is always shown as agent@machine.
	Agent   string
	Machine string
	NodeID  string
	SentAt  time.Time
	Body    string
}

// Sender renders who posted the message, in the form a header takes.
func (m ChatMessage) Sender() string { return m.Agent + "@" + m.Machine }

// ChatChannel is one channel, known to every machine sharing the store.
type ChatChannel struct {
	Name      string
	CreatedBy string // agent@machine
	CreatedAt time.Time
}

// ChatOperator is the sender name of a message posted from outside any agent's
// pane: the human at a shell.
const ChatOperator = "operator"

// MaxChatBodyBytes bounds one message. Chat is for coordinating, and every byte
// of it is read into some agent's context: a file belongs in the repository,
// with the message naming it.
const MaxChatBodyBytes = 8 << 10

var chatChannelRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// NormalizeChatChannel folds a channel as typed ("#General", "general") to its
// stored name. The '#' is optional because an unquoted one starts a shell
// comment, so the bare form is what a hurried caller ends up typing.
func NormalizeChatChannel(raw string) (string, error) {
	name := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "#"))
	if name == "" {
		return "", errors.New(`a channel name is required, quoted — "#general" — because an unquoted # starts a shell comment`)
	}
	if !chatChannelRE.MatchString(name) {
		return "", fmt.Errorf("%q is not a channel name: use up to 64 letters, digits, - and _, starting with a letter or digit", raw)
	}
	return name, nil
}

// ChatHeader is a parsed message header: "from:agent@machine;to:#channel".
type ChatHeader struct {
	// Agent and Machine are empty when the header leaves them out, which means
	// "whoever is running this command".
	Agent   string
	Machine string
	Channel string // normalized
}

// ChatHeaderUsage is the header's form, for error messages and help.
const ChatHeaderUsage = `"from:agent@machine;to:#channel"`

// ParseChatHeader reads a message header. `from:` and its `@machine` are
// optional; `to:` is not, and takes only a '#channel': without the '#' it
// could as well be an agent's name, and there are no direct messages.
//
// A segment with neither key continues the previous one: a machine label is
// free text and may itself contain a ';'.
func ParseChatHeader(raw string) (ChatHeader, error) {
	var from, to *string
	var last *string
	for _, seg := range strings.Split(raw, ";") {
		key, value, _ := strings.Cut(strings.TrimSpace(seg), ":")
		var slot **string
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "from":
			slot = &from
		case "to":
			slot = &to
		default:
			if last == nil {
				return ChatHeader{}, fmt.Errorf("%q is not a message header: write %s", raw, ChatHeaderUsage)
			}
			*last += ";" + seg
			continue
		}
		if *slot != nil {
			return ChatHeader{}, fmt.Errorf("the header names %s: twice: write %s", strings.TrimSpace(key), ChatHeaderUsage)
		}
		v := value
		*slot, last = &v, &v
	}
	var h ChatHeader
	if to == nil || strings.TrimSpace(*to) == "" {
		return h, fmt.Errorf("the header has no to: — write %s", ChatHeaderUsage)
	}
	dest := strings.TrimSpace(*to)
	if !strings.HasPrefix(dest, "#") {
		return h, fmt.Errorf("to:%s is not a channel: messages go to a #channel only, there are no direct messages — write %s",
			dest, ChatHeaderUsage)
	}
	var err error
	if h.Channel, err = NormalizeChatChannel(dest); err != nil {
		return ChatHeader{}, err
	}
	if from != nil {
		agent, machine, qualified := strings.Cut(strings.TrimSpace(*from), "@")
		h.Agent, h.Machine = strings.TrimSpace(agent), strings.TrimSpace(machine)
		if h.Agent == "" || (qualified && h.Machine == "") {
			return ChatHeader{}, fmt.Errorf("from:%s does not name a sender: write %s, or leave from: out", *from, ChatHeaderUsage)
		}
	}
	return h, nil
}

// ansiSeq matches a terminal escape sequence: CSI, OSC (to BEL or ST), or a
// two-byte escape.
var ansiSeq = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?|[ -~])")

// unprintable reports a rune that acts on a terminal or shows nothing there.
// The second kind matters as much: a model reads it, so it could carry text to
// an agent that the operator looking at the same message never sees (tag
// characters, zero-width spaces, variation selectors). An emoji joined by a
// zero-width joiner shows as its parts instead, which loses nothing said.
func unprintable(r rune) bool {
	return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}

// CleanChatBody makes a body safe to print on a terminal — no escape
// sequences, no control or invisible characters beyond newline and tab — and
// refuses an empty or oversized one.
//
// It is applied when a message is written AND when one arrives from another
// machine, whose build is not this one's to trust.
func CleanChatBody(raw string) (string, error) {
	s := strings.ToValidUTF8(raw, "\uFFFD")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = ansiSeq.ReplaceAllString(s, "")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\r' || r == '\u2028' || r == '\u2029':
			return '\n'
		case unprintable(r):
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("the message is empty")
	}
	if len(s) > MaxChatBodyBytes {
		return "", fmt.Errorf("the message is %d bytes, over the %d limit: put the content in a file and name it here",
			len(s), MaxChatBodyBytes)
	}
	return s, nil
}

// ChatLabel cleans a machine label or sender name for printing on one line.
func ChatLabel(raw string) string {
	s := strings.Map(func(r rune) rune {
		if unprintable(r) || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, ansiSeq.ReplaceAllString(strings.ToValidUTF8(raw, ""), ""))
	s = strings.TrimSpace(s)
	for len(s) > 128 {
		_, n := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-n]
	}
	return s
}

var chatAgentRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// ChatFromPeer checks a message another machine sent, whose build is not this
// one's to trust: everything a reader will see is cleaned or refused, and the
// sending machine is whoever the connection or the database says it is, never
// what the message claims. label is that machine's name, "" when unknown.
func ChatFromPeer(m ChatMessage, nodeID, label string, now time.Time) (ChatMessage, error) {
	if m.ID == "" || len(m.ID) > 64 {
		return m, errors.New("the message has no usable id")
	}
	if !chatAgentRE.MatchString(m.Agent) {
		return m, fmt.Errorf("%q is not an agent name", ChatLabel(m.Agent))
	}
	var err error
	if m.Channel, err = NormalizeChatChannel(m.Channel); err != nil {
		return m, err
	}
	if m.Body, err = CleanChatBody(m.Body); err != nil {
		return m, err
	}
	if m.SentAt.After(now) {
		m.SentAt = now // that machine's clock is ahead
	}
	m.Seq, m.NodeID, m.Machine = 0, nodeID, ChatMachine(label, "", nodeID)
	return m, nil
}

// ChatMachine is a machine's name in a sender: its configured label, else its
// hostname, else its node id.
func ChatMachine(label, hostname, nodeID string) string {
	for _, s := range []string{label, hostname} {
		if s = ChatLabel(s); s != "" {
			return s
		}
	}
	return NodeLabelOrID(NodeInfo{ID: nodeID})
}

// chatPrefix is everything before the body: sequence number, time, channel and
// sender.
func (m ChatMessage) chatPrefix() string {
	return fmt.Sprintf("%d %s #%s %s: ", m.Seq, m.SentAt.UTC().Format("2006-01-02T15:04:05Z"), m.Channel, m.Sender())
}

// Text renders the message for reading. Continuation lines are INDENTED: a body
// is another agent's text, and one that printed flush left could forge the
// next message, sender included.
func (m ChatMessage) Text() string {
	return m.chatPrefix() + strings.ReplaceAll(m.Body, "\n", "\n    ")
}

// Line renders the message on exactly one line, for a stream whose reader is
// woken once per line. A newline shows as \n and a backslash as \\, so a typed
// \n cannot pass for a line break, nor what follows it for another message.
func (m ChatMessage) Line() string {
	return m.chatPrefix() + chatLineEscaper.Replace(m.Body)
}

var chatLineEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`)

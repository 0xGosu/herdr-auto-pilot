package domain

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ChatEveryone is the mention that names everyone in the channel (@channel).
// An agent that is itself called "channel" is reached as @channel@machine.
const ChatEveryone = "channel"

// ChatWake is one mention waiting to wake one agent of this machine.
type ChatWake struct {
	Seq     int64
	Channel string
	AgentID string
	// TerminalID is the terminal the agent ran in when it was mentioned: herdr
	// reuses pane ids, and the next tenant was not the one mentioned.
	TerminalID string
	Sender     string // agent@machine
	DueAt      time.Time
	// Everyone marks an @channel wake, which starts that channel's cooldown.
	// Not stored.
	Everyone bool
}

// ChatMentions is who a message names on ONE machine.
type ChatMentions struct {
	Everyone bool
	Names    []string // agent names, lower case, each once
	// Full is the subset written as "@name@machine", which is what the
	// orchestrator answers to.
	Full []string
}

// None reports that the message names nobody here.
func (m ChatMentions) None() bool { return !m.Everyone && len(m.Names) == 0 }

// chatMentionRE takes in every character AgentNameRE does.
var chatMentionRE = regexp.MustCompile(`@([A-Za-z0-9][A-Za-z0-9_-]{0,31})`)

// chatCodeRE matches fenced and inline code, closed: a stray backtick must not
// silence the rest of the message.
var chatCodeRE = regexp.MustCompile("(?s:```.*?```)|`[^`\n]+`")

// ParseChatMentions finds the mentions in body that apply to the machine
// called machine: "@name" applies everywhere, "@name@machine" there only.
//
// An @ inside a word (an email address) or before a path (@types/node) is not a
// mention, nor is anything in code: quoting `@channel` must not wake the
// channel. An unquoted machine label is matched against THIS machine's label
// rather than parsed, since a label is free text and may hold spaces.
func ParseChatMentions(body, machine string) ChatMentions {
	var out ChatMentions
	add := func(to *[]string, name string) {
		if name != "" && !slices.Contains(*to, name) {
			*to = append(*to, name)
		}
	}
	body = chatCodeRE.ReplaceAllString(body, " ")
	for _, m := range chatMentionRE.FindAllStringSubmatchIndex(body, -1) {
		if before, _ := utf8.DecodeLastRuneInString(body[:m[0]]); m[0] > 0 &&
			(chatWordRune(before) || strings.ContainsRune("@/.-+", before)) {
			continue
		}
		name, rest := strings.ToLower(body[m[2]:m[3]]), body[m[3]:]
		if strings.HasPrefix(rest, "/") {
			continue
		}
		if next, _ := utf8.DecodeRuneInString(rest); chatWordRune(next) {
			continue // a longer word than any agent name
		}
		// "@crow- see": the dash is punctuation, unless an agent is called that.
		bare := strings.TrimRight(name, "-_")
		if label, qualified := strings.CutPrefix(rest, "@"); qualified {
			if !chatLabelAt(label, machine) {
				continue
			}
			add(&out.Full, bare)
			add(&out.Full, name)
		} else if bare == ChatEveryone {
			out.Everyone = true
			continue
		}
		add(&out.Names, bare)
		add(&out.Names, name)
	}
	return out
}

func chatWordRune(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }

// chatLabelAt reports whether text starts with the machine label as a whole
// word: "mac" is not the machine in "mac.local", but it is in "mac.".
func chatLabelAt(text, label string) bool {
	if label == "" || len(text) < len(label) || !strings.EqualFold(text[:len(label)], label) {
		return false
	}
	rest := text[len(label):]
	r, n := utf8.DecodeRuneInString(rest)
	if r == '.' {
		r, _ = utf8.DecodeRuneInString(rest[n:])
	}
	return n == 0 || (!chatWordRune(r) && r != '-')
}

// maxWakeChannels bounds one wake line. The rest wait for the next wake.
const maxWakeChannels = 3

// ChatWakeReadLimit is how many messages a woken reader is told to read: more
// than `read` shows by default, because its mention may lie well back in what
// was said since, and a wake is given only once.
const ChatWakeReadLimit = 50

// ChatWakeLine renders the line that wakes an agent, and which of the wakes it
// covers. It never carries any of the message: the text it does carry from
// another machine, the sender, is reduced to name characters first, because
// this line is typed into an agent as if a person had written it.
func ChatWakeLine(wakes []ChatWake) (line string, seqs []int64) {
	var order []string
	senders := map[string][]string{}
	for _, w := range wakes {
		if _, ok := senders[w.Channel]; !ok {
			if len(order) == maxWakeChannels {
				continue
			}
			order = append(order, w.Channel)
		}
		seqs = append(seqs, w.Seq)
		if s := chatSenderToken(w.Sender); !slices.Contains(senders[w.Channel], s) {
			senders[w.Channel] = append(senders[w.Channel], s)
		}
	}
	if len(order) == 0 {
		return "", nil
	}
	where := make([]string, len(order))
	reads := make([]string, len(order))
	for i, ch := range order {
		who := senders[ch]
		where[i] = fmt.Sprintf("in #%s by %s", ch, who[len(who)-1])
		if len(who) > 1 {
			where[i] += " and others"
		}
		reads[i] = fmt.Sprintf(`hap chat channel read "#%s" --limit %d`, ch, ChatWakeReadLimit)
	}
	return fmt.Sprintf("You were mentioned %s. Run: %s", strings.Join(where, ", "), strings.Join(reads, " && ")), seqs
}

// chatSenderToken reduces agent@machine to one short word.
func chatSenderToken(sender string) string {
	agent, machine, _ := strings.Cut(sender, "@")
	return chatToken(agent) + "@" + chatToken(machine)
}

func chatToken(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < utf8.RuneSelf && (chatWordRune(r) || r == '-' || r == '.') {
			return r
		}
		return '_'
	}, s)
	if len(s) > 40 {
		s = s[:40]
	}
	if s == "" {
		return "unknown"
	}
	return s
}

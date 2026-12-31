package main

import "strings"

// commandAliases are the other names the command switches answer to, beside
// the ones commandList shows.
var commandAliases = []string{"/?", "/reset", "/init", "/agent", "/kb", "/licenses", "/sh", "/perms", "/quit"}

// knownCommand reports whether name is one of our /commands.
func knownCommand(name string) bool {
	for _, c := range commandList {
		if c.name == name {
			return true
		}
	}
	for _, a := range commandAliases {
		if a == name {
			return true
		}
	}
	return false
}

// isCommand reports whether line is a command: its first word is one of ours.
// Anything else that starts with "/" — a pasted "// comment", a path — is text
// for the model, as typed.
func isCommand(line string) bool {
	name, _ := splitCommand(line)
	return knownCommand(name)
}

// nearCommand is the command a bare /word is one typo away from, "" when none.
// Only a /word of letters counts, so a comment or a path never does.
func nearCommand(line string) string {
	name, _ := splitCommand(line)
	if len(name) < 2 || name[0] != '/' || knownCommand(name) {
		return ""
	}
	for _, r := range name[1:] {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return ""
		}
	}
	name = strings.ToLower(name)
	if knownCommand(name) {
		return name
	}
	for _, c := range commandList {
		if oneEditApart(name, c.name) {
			return c.name
		}
	}
	for _, a := range commandAliases {
		if oneEditApart(name, a) {
			return a
		}
	}
	return ""
}

// oneEditApart reports whether a and b differ by one inserted, dropped or
// changed letter, or two neighbors swapped.
func oneEditApart(a, b string) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	switch len(b) - len(a) {
	case 0:
		var diff []int
		for i := range a {
			if a[i] != b[i] {
				diff = append(diff, i)
			}
		}
		switch len(diff) {
		case 1:
			return true
		case 2:
			i, j := diff[0], diff[1]
			return j == i+1 && a[i] == b[j] && a[j] == b[i]
		}
		return false
	case 1:
		i := 0
		for i < len(a) && a[i] == b[i] {
			i++
		}
		return a[i:] == b[i+1:]
	}
	return false
}

// typoGuard holds back a line that looks like a mistyped command once, so a
// slip like "/ia key openai sk-…" doesn't go to the model with the key in it.
// The same line again goes through as text.
type typoGuard struct{ held string }

// check returns what to tell the user when line is held back, "" when it may go.
func (g *typoGuard) check(line string) string {
	near := nearCommand(line)
	unknown := near == "" && loneUnknownCommand(line)
	if (near == "" && !unknown) || line == g.held {
		g.held = ""
		return ""
	}
	g.held = line
	name, _ := splitCommand(line)
	if unknown {
		return name + " isn't a command — /help lists them. Enter it again to send it to the model as it is"
	}
	return name + " isn't a command — did you mean " + near + "? Enter it again to send it to the model as it is"
}

// loneUnknownCommand reports whether line is nothing but a /word of letters
// that isn't one of ours, like "/continue". Reported: that went to the model
// as text without a word, and looked accepted — the model just carried on.
// Only a line of that one word: "/etc is full" or a path is meant as text.
func loneUnknownCommand(line string) bool {
	line = strings.TrimSpace(line)
	if len(line) < 2 || line[0] != '/' || knownCommand(strings.ToLower(line)) {
		return false
	}
	for _, r := range line[1:] {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && r != '-' {
			return false
		}
	}
	return true
}

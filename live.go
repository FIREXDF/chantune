package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

// Discord limits message edits, so the card does not move every second.
const liveDelay = 5 * time.Second

// liveMessage is the card that follows playback. One per player.
type liveMessage struct {
	channel, id snowflake.ID
	cover       string // artwork already uploaded on the message...
	file        string // ...and its file name
}

func clock(d time.Duration) string {
	s := int(d.Seconds())
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

func progressBar(at time.Duration, seconds int) string {
	total := time.Duration(seconds) * time.Second
	if total <= 0 {
		return "`" + clock(at) + "`"
	}
	at = min(at, total)
	const width = 16
	pos := int(at * (width - 1) / total)
	return strings.Repeat("━", pos) + "●" + strings.Repeat("─", width-1-pos) + " `" + clock(at) + " / " + clock(total) + "`"
}

// shown makes a just posted card the live one, and deletes the card it replaces.
func (ps *players) shown(guild snowflake.ID, a answer, msg *discord.Message, files []*discord.File) {
	if !a.live {
		return
	}
	live := liveMessage{channel: msg.ChannelID, id: msg.ID}
	if len(files) > 0 {
		live.cover, live.file = a.cover, files[0].Name
	}
	ps.mu.Lock()
	var old liveMessage
	if p := ps.m[guild]; p != nil {
		old, p.live = p.live, live
	}
	ps.mu.Unlock()
	if old.id != 0 && old.id != live.id {
		if err := ps.rest.DeleteMessage(old.channel, old.id); err != nil {
			slog.Warn("ancienne carte", "err", err)
		}
	}
}

// follow keeps the live card up to date until the player stops.
func (ps *players) follow(ctx context.Context, p *player) {
	tick := time.NewTicker(liveDelay)
	defer tick.Stop()
	last := ""
	for {
		select {
		case <-ctx.Done():
			ps.mu.Lock()
			live := p.live
			ps.mu.Unlock()
			if live.id != 0 && last != fmt.Sprint(live.id, "idle") {
				ps.edit(p, live, answer{text: "Lecture arrêtée."})
			}
			return
		case <-tick.C:
		case <-p.poke:
		}

		ps.mu.Lock()
		live := p.live
		var a answer
		var key string
		if p.current != nil {
			a = p.card()
			key = fmt.Sprint(live.id, p.current.ID, a.label, a.progress, a.shuffle, a.text)
		} else if p.idle() {
			a = answer{text: "Lecture terminée."}
			key = fmt.Sprint(live.id, "idle")
		}
		ps.mu.Unlock()
		// key is empty while the first song starts.
		if live.id == 0 || key == "" || key == last {
			continue
		}
		ps.edit(p, live, a)
		last = key
	}
}

func (ps *players) edit(p *player, live liveMessage, a answer) {
	same := a.cover != "" && a.cover == live.cover
	if same {
		a.file = live.file // keep the artwork already on the message
	}
	msg := a.update(ps.navi)
	if same {
		msg.Attachments = nil
	}
	next := live
	if !same {
		next.cover, next.file = "", ""
		if len(msg.Files) > 0 {
			next.cover, next.file = a.cover, msg.Files[0].Name
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := ps.rest.UpdateMessage(live.channel, live.id, msg, rest.WithCtx(ctx))
	if err != nil {
		slog.Warn("carte", "err", err)
		next.cover, next.file = "", "" // upload again next time
		if rest.IsJSONErrorCode(err, rest.JSONErrorCodeUnknownMessage, rest.JSONErrorCodeMissingAccess, rest.JSONErrorCodeLackPermissionsToPerformAction) {
			next = liveMessage{}
		}
	}
	ps.mu.Lock()
	if p.live == live { // unless a newer card took over
		p.live = next
	}
	ps.mu.Unlock()
}

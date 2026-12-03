package main

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
)

var errOtherChannel = errors.New("je joue déjà dans un autre salon vocal")

type player struct {
	channel   snowflake.ID
	connected bool
	queue     []Song
	current   *Song
	paused    bool
	frames    int // 20 ms frames of current already sent
	live      liveMessage
	shuffle   bool // the queue is kept in random order
	skip      context.CancelFunc
	stop      context.CancelFunc
	wake      chan struct{} // tells an idle player that songs came in
	poke      chan struct{} // redraws the live card now
	ended     bool          // leaving; songs queued from here on start a new player
}

// idleDelay is how long the bot stays in voice with nothing to play.
const idleDelay = 3 * time.Minute

// players holds one player per guild. mu guards the map and every player field.
type players struct {
	mu   sync.Mutex
	m    map[snowflake.ID]*player
	navi *Navidrome
	// conn makes the guild voice connection.
	conn func(snowflake.ID) voice.Conn
	// status shows a song in the bot presence, nil clears it.
	status func(*Song)
	rest   rest.Rest
	wg     sync.WaitGroup
}

// add queues songs; started tells whether the first one plays right away.
func (ps *players) add(guild, channel snowflake.ID, songs []Song) (started bool, err error) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if p := ps.m[guild]; p != nil {
		started = p.idle()
		if p.channel != channel {
			if !p.ended && !(p.connected && started) {
				return false, errOtherChannel
			}
			// Idle elsewhere: leave, then come back in the new channel.
			p.channel = channel
			p.end()
		}
		p.queue = append(p.queue, songs...)
		if p.shuffle {
			p.mix()
		}
		notify(p.wake)
		notify(p.poke)
		return started, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &player{channel: channel, queue: slices.Clone(songs), stop: cancel, wake: make(chan struct{}, 1), poke: make(chan struct{}, 1)}
	ps.m[guild] = p
	ps.wg.Go(func() { ps.run(ctx, guild, channel, p) })
	ps.wg.Go(func() { ps.follow(ctx, p) })
	return true, nil
}

// notify wakes the reader of c, unless a signal already waits.
func notify(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// idle tells whether nothing plays or waits. Call under lock.
func (p *player) idle() bool { return p.current == nil && len(p.queue) == 0 }

// mix puts the whole queue in random order. Call under lock.
func (p *player) mix() {
	// A copy: cards being drawn may still read the former slice.
	p.queue = slices.Clone(p.queue)
	rand.Shuffle(len(p.queue), func(i, j int) { p.queue[i], p.queue[j] = p.queue[j], p.queue[i] })
}

// end makes the player leave. Call under lock.
func (p *player) end() {
	p.queue, p.current, p.paused = nil, nil, false
	p.connected, p.ended = false, true
	p.stop()
}

// card shows the current song. Call under lock, with a current song.
func (p *player) card() answer {
	a := card(p.current, p.paused, p.queue)
	a.shuffle = p.shuffle
	a.progress = progressBar(time.Duration(p.frames)*20*time.Millisecond, p.current.Duration)
	return a
}

// nextCard shows the first queued song, about to play. Call under lock, with a queue.
func (p *player) nextCard() answer {
	a := card(&p.queue[0], false, p.queue[1:])
	a.shuffle = p.shuffle
	return a
}

// with runs f on the guild player, under lock, if it plays in that channel.
func (ps *players) with(guild, channel snowflake.ID, f func(*player)) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if p := ps.m[guild]; p != nil && p.channel == channel {
		f(p)
	}
}

// botMoved follows the bot's own voice state; nil means kicked.
func (ps *players) botMoved(guild snowflake.ID, channel *snowflake.ID) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	p := ps.m[guild]
	// Not connected yet: this is the late "left" event of the former player.
	if p == nil || !p.connected {
		return
	}
	if channel == nil {
		p.stop()
	} else {
		p.channel = *channel
	}
}

func (ps *players) stopAll() {
	ps.mu.Lock()
	for _, p := range ps.m {
		p.stop()
	}
	ps.mu.Unlock()
	ps.wg.Wait()
}

// refreshStatus shows a song still playing somewhere, as all servers share the presence.
func (ps *players) refreshStatus() {
	ps.mu.Lock()
	var song *Song
	for _, p := range ps.m {
		if p.current != nil {
			song = p.current
		}
	}
	ps.mu.Unlock()
	ps.status(song)
}

func (ps *players) run(ctx context.Context, guild, channel snowflake.ID, p *player) {
	conn := ps.conn(guild)
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn.Close(cctx)
		cancel()
		p.stop()
		ps.mu.Lock()
		delete(ps.m, guild)
		late, ch := p.queue, p.channel
		ps.mu.Unlock()
		ps.refreshStatus()
		// Songs added while the connection was closing.
		if p.ended && len(late) > 0 {
			if _, err := ps.add(guild, ch, late); err != nil {
				slog.Error("reprise", "err", err)
			}
		}
	}()

	octx, cancel := context.WithTimeout(ctx, 20*time.Second)
	err := conn.Open(octx, channel, false, true)
	cancel()
	if err != nil {
		slog.Error("connexion vocale", "err", err)
		return
	}
	ps.mu.Lock()
	p.connected = true
	ps.mu.Unlock()

	for ctx.Err() == nil {
		ps.mu.Lock()
		if len(p.queue) == 0 {
			p.current, p.paused = nil, false
			ps.mu.Unlock()
			ps.refreshStatus()
			select {
			case <-ctx.Done():
			case <-p.wake:
			case <-time.After(idleDelay):
				ps.mu.Lock()
				if len(p.queue) == 0 {
					p.end()
				}
				ps.mu.Unlock()
			}
			continue
		}
		song := p.queue[0]
		p.queue = p.queue[1:]
		p.current, p.paused, p.frames = &song, false, 0
		tctx, skip := context.WithCancel(ctx)
		p.skip = skip
		ps.mu.Unlock()

		ps.status(&song)
		if err := ps.play(tctx, conn, p, song); err != nil && tctx.Err() == nil {
			slog.Error("lecture", "morceau", song.String(), "err", err)
		}
		skip()
	}
}

func (ps *players) play(ctx context.Context, conn voice.Conn, p *player, song Song) error {
	body, err := ps.navi.stream(ctx, song.ID)
	if err != nil {
		return err
	}
	defer body.Close()

	// shortcut: 10 min of audio held in memory, so a pause rarely stalls the download; spool to disk if long mixes get cut.
	frames := make(chan []byte, 10*60*50)
	var readErr error
	go func() {
		defer close(frames)
		readErr = readOpus(body, func(f []byte) error {
			select {
			case frames <- f:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()

	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	err = conn.SetSpeaking(sctx, voice.SpeakingFlagMicrophone)
	cancel()
	if err != nil {
		slog.Warn("speaking", "err", err)
	}
	silence := 0
	// Discord needs silence after audio, or it smears the last frame.
	defer func() {
		for ; silence < 5; silence++ {
			conn.UDP().Write(voice.SilenceAudioFrame)
			time.Sleep(20 * time.Millisecond)
		}
	}()

	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
		if !conn.DAVE().Ready() {
			continue
		}
		ps.mu.Lock()
		paused := p.paused
		ps.mu.Unlock()
		if !paused {
			select {
			case f, ok := <-frames:
				if !ok {
					return readErr
				}
				ps.mu.Lock()
				p.frames++
				ps.mu.Unlock()
				silence = 0
				// Lost while voice reconnects; a real disconnect arrives through botMoved.
				conn.UDP().Write(f)
				continue
			default:
			}
		}
		if silence < 5 {
			conn.UDP().Write(voice.SilenceAudioFrame)
			silence++
		}
	}
}

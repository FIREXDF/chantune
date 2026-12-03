package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/disgoorg/disgo"
	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/handler/middleware"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
	"github.com/thomas-vilte/dave-go/session"
)

var slashCommands = []struct {
	name, desc string
	opts       []discord.ApplicationCommandOption
}{
	{"play", "Joue un morceau, un album ou une playlist de Navidrome", []discord.ApplicationCommandOption{
		discord.ApplicationCommandOptionString{
			Name: "recherche", Description: "Titre, artiste, album ou playlist", Required: true, Autocomplete: true,
		},
	}},
	{"pause", "Met en pause ou reprend la lecture", nil},
	{"skip", "Passe au morceau suivant", nil},
	{"stop", "Vide la file et quitte le salon", nil},
	{"queue", "Affiche la file d'attente", nil},
	{"shuffle", "Active ou coupe la lecture aléatoire", nil},
	{"help", "Affiche les commandes", nil},
}

func commands() []discord.ApplicationCommandCreate {
	var out []discord.ApplicationCommandCreate
	for _, c := range slashCommands {
		out = append(out, discord.SlashCommandCreate{
			Name: c.name, Description: c.desc, Options: c.opts,
			Contexts: []discord.InteractionContextType{discord.InteractionContextTypeGuild},
		})
	}
	return out
}

// short cuts s to limit characters.
func short(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit-1]) + "…"
}

func queueText(queue []Song) string {
	if len(queue) == 0 {
		return "Rien après ce morceau."
	}
	var sb strings.Builder
	for i, s := range queue {
		if i == 10 {
			fmt.Fprintf(&sb, "… et %d de plus", len(queue)-10)
			break
		}
		fmt.Fprintf(&sb, "%d. %s%s\n", i+1, escaper.Replace(short(s.String(), 150)), askedBy(s.By))
	}
	return sb.String()
}

var noMentions = &discord.AllowedMentions{Parse: []discord.AllowedMentionType{}}

func main() {
	if err := run(); err != nil {
		slog.Error("arrêt", "err", err)
		os.Exit(1)
	}
}

func run() error {
	env := map[string]string{}
	for _, k := range []string{"DISCORD_TOKEN", "NAVIDROME_URL", "NAVIDROME_USER", "NAVIDROME_PASSWORD"} {
		if env[k] = os.Getenv(k); env[k] == "" {
			return fmt.Errorf("variable %s manquante", k)
		}
	}
	navi := newNavidrome(env["NAVIDROME_URL"], env["NAVIDROME_USER"], env["NAVIDROME_PASSWORD"])
	if _, err := navi.call(context.Background(), "ping.view", url.Values{}); err != nil {
		return fmt.Errorf("connexion à Navidrome : %w", err)
	}

	ps := &players{m: map[snowflake.ID]*player{}, navi: navi}
	client, err := disgo.New(env["DISCORD_TOKEN"],
		bot.WithGatewayConfigOpts(gateway.WithIntents(gateway.IntentGuilds, gateway.IntentGuildVoiceStates, gateway.IntentGuildMessages, gateway.IntentMessageContent)),
		bot.WithCacheConfigOpts(cache.WithCaches(cache.FlagVoiceStates)),
		bot.WithVoiceManagerConfigOpts(voice.WithDaveSessionCreateFunc(session.CreateFunc())),
		bot.WithEventListeners(ps.routes()),
		bot.WithEventListenerFunc(func(e *events.GuildVoiceStateUpdate) {
			if e.VoiceState.UserID == e.Client().ApplicationID {
				ps.botMoved(e.VoiceState.GuildID, e.VoiceState.ChannelID)
			}
		}),
		bot.WithEventListenerFunc(ps.onMessage),
	)
	if err != nil {
		return err
	}
	defer client.Close(context.Background())
	ps.rest = client.Rest
	ps.conn = client.VoiceManager.CreateConn
	ps.status = func(s *Song) { showStatus(client, s) }

	if err := handler.SyncCommands(client, commands(), nil); err != nil {
		return fmt.Errorf("envoi des commandes : %w", err)
	}
	if err := client.OpenGateway(context.Background()); err != nil {
		return err
	}
	defer ps.stopAll()
	slog.Info("chantune est prêt")

	sig, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	<-sig.Done()
	return nil
}

func showStatus(client *bot.Client, s *Song) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	opts := []gateway.PresenceOpt{gateway.WithOnlineStatus(discord.OnlineStatusOnline), func(p *gateway.MessageDataPresenceUpdate) {
		p.Activities = []discord.Activity{} // Discord wants a list, not null
	}}
	if s != nil {
		opts = append(opts, gateway.WithListeningActivity(short(s.String(), 128)))
	}
	if err := client.SetPresence(ctx, opts...); err != nil {
		slog.Warn("statut", "err", err)
	}
}

// onMessage runs prefix commands.
func (ps *players) onMessage(e *events.GuildMessageCreate) {
	name, arg, ok := parsePrefix(e.Message.Content)
	if !ok || e.Message.Author.Bot {
		return
	}
	go func() { // joining voice needs the event loop free
		channel := userChannel(e.Client(), e.GuildID, e.Message.Author.ID)
		a := ps.do(name, e.GuildID, channel, e.Message.Author.ID, arg)
		msg := a.create(ps.navi).WithMessageReferenceByID(e.MessageID)
		sent, err := ps.rest.CreateMessage(e.ChannelID, msg)
		if err != nil {
			slog.Error("réponse", "err", err)
			return
		}
		ps.shown(e.GuildID, a, sent, msg.Files)
		if a.added {
			// Discord has no private replies to plain messages.
			time.Sleep(5 * time.Second)
			if err := ps.rest.DeleteMessage(sent.ChannelID, sent.ID); err != nil {
				slog.Warn("confirmation", "err", err)
			}
		}
	}()
}

type (
	updateFunc func(discord.MessageUpdate, ...rest.RequestOpt) (*discord.Message, error)
	createFunc func(discord.MessageCreate, ...rest.RequestOpt) (*discord.Message, error)
)

// routes handles slash commands, buttons, menus and the modal.
func (ps *players) routes() bot.EventListener {
	r := handler.New()
	r.Use(middleware.Go) // joining voice needs the event loop free

	r.Autocomplete("/play", func(e *handler.AutocompleteEvent) error {
		choices := []discord.AutocompleteChoice{}
		// Discord drops answers after 3 s.
		ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
		defer cancel()
		found, err := ps.navi.candidates(ctx, "play", strings.TrimSpace(e.Data.String("recherche")))
		if err != nil {
			slog.Error("recherche", "err", err)
		}
		for _, c := range found {
			choices = append(choices, discord.AutocompleteChoiceString{Name: short(c.Label, 100), Value: c.Value})
		}
		return e.AutocompleteResult(choices)
	})

	post := func(send updateFunc, guild snowflake.ID, a answer) error {
		update := a.update(ps.navi)
		msg, err := send(update)
		if err != nil {
			return err
		}
		ps.shown(guild, a, msg, update.Files)
		return nil
	}

	// followup answers next to the message: cards for all, the rest for the user alone.
	followup := func(send createFunc, guild snowflake.ID, a answer) error {
		msg := a.create(ps.navi)
		if !a.live {
			msg.Flags = msg.Flags.Add(discord.MessageFlagEphemeral)
		}
		sent, err := send(msg)
		if err != nil {
			return err
		}
		ps.shown(guild, a, sent, msg.Files)
		return nil
	}

	// launch turns a private reply into a public card.
	launch := func(update updateFunc, create createFunc, guild snowflake.ID, a answer) error {
		// The private reply comes first: Discord gives its privacy to the first followup.
		if err := post(update, guild, answer{text: "C'est parti."}); err != nil {
			return err
		}
		return followup(create, guild, a)
	}

	for _, c := range slashCommands {
		name := c.name
		r.Command("/"+name, func(e *handler.CommandEvent) error {
			if err := e.DeferCreateMessage(name == "play"); err != nil {
				return err
			}
			channel := userChannel(e.Client(), *e.GuildID(), e.User().ID)
			a := ps.do(name, *e.GuildID(), channel, e.User().ID, e.SlashCommandInteractionData().String("recherche"))
			if name != "play" || !a.live {
				return post(e.UpdateInteractionResponse, *e.GuildID(), a)
			}
			return launch(e.UpdateInteractionResponse, e.CreateFollowupMessage, *e.GuildID(), a)
		})
	}

	// A click changes the message it sits on; errors go to the clicker alone.
	click := func(e *handler.ComponentEvent, name, arg string) error {
		if e.GuildID() == nil {
			return nil
		}
		if err := e.DeferUpdateMessage(); err != nil {
			return err
		}
		guild := *e.GuildID()
		a := ps.do(name, guild, userChannel(e.Client(), guild, e.User().ID), e.User().ID, arg)
		private := e.Message.Flags.Has(discord.MessageFlagEphemeral)
		switch {
		case a.fail:
			return followup(e.CreateFollowupMessage, guild, a)
		case a.added && !private:
			// A public menu goes away; only the clicker gets the confirmation.
			if err := followup(e.CreateFollowupMessage, guild, a); err != nil {
				return err
			}
			return e.DeleteInteractionResponse()
		case a.live && private:
			return launch(e.UpdateInteractionResponse, e.CreateFollowupMessage, guild, a)
		}
		return post(e.UpdateInteractionResponse, guild, a)
	}
	for _, name := range []string{"pause", "skip", "queue", "shuffle", "stop"} {
		r.Component("/"+name, func(e *handler.ComponentEvent) error { return click(e, name, "") })
	}
	r.Component("/add", func(e *handler.ComponentEvent) error { return e.Modal(addModal()) })
	r.Modal("/add", func(e *handler.ModalEvent) error {
		if e.GuildID() == nil {
			return nil
		}
		if err := e.DeferUpdateMessage(); err != nil { // the card itself stays
			return err
		}
		channel := userChannel(e.Client(), *e.GuildID(), e.User().ID)
		a := ps.do("play", *e.GuildID(), channel, e.User().ID, e.Data.Text("recherche"))
		return followup(e.CreateFollowupMessage, *e.GuildID(), a)
	})
	r.Component("/pick", func(e *handler.ComponentEvent) error {
		values := e.StringSelectMenuInteractionData().Values
		if len(values) != 1 {
			return nil
		}
		return click(e, "play", values[0])
	})
	return r
}

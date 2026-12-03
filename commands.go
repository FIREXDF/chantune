package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"unicode"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
)

const prefix = ";"

const helpText = "### Commandes\n" +
	"`" + prefix + "play titre` : joue un morceau, un album ou une playlist\n" +
	"`" + prefix + "album nom` : joue un album\n" +
	"`" + prefix + "playlist nom` : joue une playlist\n" +
	"`" + prefix + "pause` : met en pause ou reprend\n" +
	"`" + prefix + "skip` : passe au morceau suivant\n" +
	"`" + prefix + "shuffle` : active ou coupe la lecture aléatoire\n" +
	"`" + prefix + "queue` : montre le morceau en cours et la file\n" +
	"`" + prefix + "stop` : vide la file et quitte le salon\n" +
	"`" + prefix + "help` : affiche cette aide\n" +
	"-# Elles marchent aussi avec `/`, sauf album et playlist : utilise `/play`."

// parsePrefix splits ";play some song" into name and argument.
func parsePrefix(content string) (name, arg string, ok bool) {
	rest, ok := strings.CutPrefix(content, prefix)
	if !ok {
		return "", "", false
	}
	name = rest
	if i := strings.IndexFunc(rest, unicode.IsSpace); i >= 0 {
		name, arg = rest[:i], strings.TrimSpace(rest[i:])
	}
	name = strings.ToLower(name)
	switch name {
	case "play", "album", "playlist", "pause", "skip", "stop", "queue", "shuffle", "help":
		return name, arg, true
	}
	return "", "", false
}

// answer is what a command shows: a card when title is set, plain text otherwise.
type answer struct {
	text, label, title, cover string
	choices                   []Choice
	paused                    bool
	shuffle                   bool
	by                        snowflake.ID
	progress                  string
	live                      bool   // the card follows playback
	file                      string // artwork already on the message, instead of an upload
	fail                      bool   // after a click, shown only to the clicker
	added                     bool   // a confirmation: the live card already shows the result
}

func failed(text string) answer { return answer{text: text, fail: true} }

var escaper = strings.NewReplacer(`\`, `\\`, "*", `\*`, "_", `\_`, "~", `\~`, "`", "\\`", "|", `\|`, "[", `\[`, "<", `\<`)

// components builds the Components V2 layout, with the artwork file if there is one.
func (a answer) components(navi *Navidrome) ([]discord.LayoutComponent, []*discord.File) {
	if len(a.choices) > 0 {
		var opts []discord.StringSelectMenuOption
		for _, c := range a.choices {
			opts = append(opts, discord.NewStringSelectMenuOption(short(c.Label, 100), c.Value))
		}
		return []discord.LayoutComponent{discord.NewContainer(
			discord.NewTextDisplay(a.text),
			discord.NewActionRow(discord.NewStringSelectMenu("/pick", "Choisis dans la liste", opts...)),
		)}, nil
	}
	if a.title == "" {
		return []discord.LayoutComponent{discord.NewContainer(discord.NewTextDisplay(a.text))}, nil
	}

	head := discord.NewTextDisplay("-# " + a.label + askedBy(a.by) + "\n### " + escaper.Replace(short(a.title, 250)))
	card := discord.NewContainer()
	var files []*discord.File
	if a.file != "" {
		card = card.AddComponents(withArt(head, a.file))
	} else if a.cover != "" {
		// Uploaded, not linked: the Navidrome URL holds the login token.
		name, data, err := navi.cover(context.Background(), a.cover)
		if err != nil {
			slog.Warn("pochette", "err", err)
		} else {
			files = append(files, discord.NewFile(name, "Pochette", bytes.NewReader(data)))
			card = card.AddComponents(withArt(head, name))
		}
	}
	if files == nil && a.file == "" {
		card = card.AddComponents(head) // a section needs its thumbnail
	}
	if a.progress != "" {
		card = card.AddComponents(discord.NewTextDisplay(a.progress))
	}
	if a.text != "" {
		card = card.AddComponents(discord.NewSmallSeparator(), discord.NewTextDisplay(a.text))
	}
	shuffle := discord.NewSecondaryButton("Aléatoire", "/shuffle")
	if a.shuffle {
		shuffle = discord.NewSuccessButton("Aléatoire : oui", "/shuffle")
	}
	pause := "Pause"
	if a.paused {
		pause = "Reprendre"
	}
	return []discord.LayoutComponent{card.AddComponents(discord.NewActionRow(
		discord.NewPrimaryButton(pause, "/pause"),
		discord.NewSecondaryButton("Suivant", "/skip"),
		discord.NewSecondaryButton("File", "/queue"),
		shuffle,
		discord.NewDangerButton("Arrêter", "/stop"),
	), discord.NewActionRow( // a row holds 5 buttons at most
		discord.NewSecondaryButton("Ajouter une musique", "/add"),
	))}, files
}

// askedBy names a user with a mention; noMentions keeps it from pinging.
func askedBy(user snowflake.ID) string {
	if user == 0 {
		return ""
	}
	return " · par <@" + user.String() + ">"
}

// addModal asks for a song. Discord has no live suggestions in modals: several results open the menu.
func addModal() discord.ModalCreate {
	input := discord.NewShortTextInput("recherche")
	input.Required, input.MaxLength, input.Placeholder = true, 100, "Titre, artiste, album ou playlist"
	return discord.NewModalCreate("/add", "Ajouter une musique", discord.NewLabel("Recherche", input))
}

func withArt(head discord.TextDisplayComponent, file string) discord.SectionComponent {
	return discord.NewSection(head).WithAccessory(discord.NewThumbnail("attachment://" + file))
}

func (a answer) create(navi *Navidrome) discord.MessageCreate {
	components, files := a.components(navi)
	msg := discord.NewMessageCreateV2(components...)
	msg.Files, msg.AllowedMentions = files, noMentions
	return msg
}

func (a answer) update(navi *Navidrome) discord.MessageUpdate {
	components, files := a.components(navi)
	msg := discord.NewMessageUpdateV2(components...)
	msg.Files, msg.AllowedMentions = files, noMentions
	msg.Attachments = &[]discord.AttachmentUpdate{} // drop the former artwork
	return msg
}

func card(current *Song, paused bool, queue []Song) answer {
	a := answer{label: "En cours", by: current.By, title: current.String(), cover: current.Cover, text: queueText(queue), paused: paused, live: true, progress: progressBar(0, current.Duration)}
	if paused {
		a.label = "En pause"
	}
	return a
}

// userChannel is the voice channel of a member, 0 when there is none.
func userChannel(c *bot.Client, guild, user snowflake.ID) snowflake.ID {
	if vs, ok := c.Caches.VoiceState(guild, user); ok && vs.ChannelID != nil {
		return *vs.ChannelID
	}
	return 0
}

// do runs a command, whether it came from a slash command, the prefix or a button.
func (ps *players) do(name string, guild, channel, user snowflake.ID, arg string) answer {
	if name == "help" {
		return answer{text: helpText}
	}
	if channel == 0 {
		return failed("Rejoins d'abord un salon vocal.")
	}
	switch name {
	case "play", "album", "playlist":
		return ps.playCommand(name, guild, channel, user, strings.TrimSpace(arg))
	}
	a := failed("Je ne suis pas dans ton salon.")
	ps.with(guild, channel, func(p *player) {
		if name == "stop" {
			p.end()
			a = answer{text: "Lecture arrêtée."}
			return
		}
		if p.current == nil {
			a = failed("Rien en cours.")
			return
		}
		switch name {
		case "pause":
			p.paused = !p.paused
			a = p.card()
		case "skip":
			p.skip()
			if len(p.queue) == 0 {
				a = answer{text: "Morceau passé. La file est vide."}
			} else {
				a = p.nextCard()
			}
		case "shuffle":
			p.shuffle = !p.shuffle
			if p.shuffle {
				p.mix()
			}
			a = p.card()
		case "queue":
			a = p.card()
		}
	})
	return a
}

func (ps *players) playCommand(kind string, guild, channel, user snowflake.ID, arg string) answer {
	if arg == "" {
		return failed("Écris ce que tu veux écouter après la commande.")
	}
	const down = "Navidrome n'a pas répondu correctement."
	ctx := context.Background()
	value := arg
	if !isChoice(arg) {
		choices, err := ps.navi.candidates(ctx, kind, arg)
		if err != nil {
			slog.Error("recherche", "err", err)
			if len(choices) == 0 {
				return failed(down)
			}
		}
		switch len(choices) {
		case 0:
			return failed("Rien trouvé.")
		case 1:
			value = choices[0].Value
		default:
			return answer{text: "Plusieurs résultats. Lequel veux-tu ?", choices: choices}
		}
	}
	found, err := ps.navi.resolve(ctx, value)
	if err != nil {
		slog.Error("play", "err", err)
		return failed(down)
	}
	if len(found.Songs) == 0 {
		return failed("Il n'y a aucun morceau là-dedans.")
	}
	for i := range found.Songs {
		found.Songs[i].By = user
	}
	started, err := ps.add(guild, channel, found.Songs)
	if err != nil {
		return failed("Je joue déjà dans un autre salon vocal.")
	}
	if started {
		a := card(&found.Songs[0], false, found.Songs[1:])
		ps.with(guild, channel, func(p *player) { // shuffle may have changed the first song
			if p.current != nil {
				a = p.card()
			} else if len(p.queue) > 0 {
				a = p.nextCard()
			}
		})
		return a
	}
	text := "Ajouté à la file : **" + escaper.Replace(short(found.Title, 250)) + "**"
	if len(found.Songs) > 1 {
		text += fmt.Sprintf(" (%d morceaux)", len(found.Songs))
	}
	return answer{text: text, added: true}
}

// isChoice tells a picked result from typed text.
func isChoice(s string) bool {
	return strings.HasPrefix(s, "song:") || strings.HasPrefix(s, "album:") || strings.HasPrefix(s, "playlist:")
}

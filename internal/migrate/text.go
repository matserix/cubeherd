package migrate

import (
	"errors"
	"slices"
	"strings"
)

// The German sentences of Job.Error and Job.Waiting. A detail, usually the error of a node, may follow after ": ",
// so none of them may contain that itself. Several messages are separated by line breaks.
const (
	textSource       = "Der Quell-Node hat nicht wie erwartet geantwortet"
	textCheck        = "Der Ziel-Node konnte nicht geprüft werden"
	textBlocked      = "Der Umzug ist auf diesen Node nicht möglich"
	textPrepare      = "Der Ziel-Node konnte nicht vorbereitet werden"
	textLock         = "Das Original konnte nicht gesperrt und gestoppt werden"
	textExport       = "Die Daten konnten auf dem Quell-Node nicht gelesen werden"
	textImport       = "Die Daten konnten auf dem Ziel-Node nicht geschrieben werden"
	textVerify       = "Die Kopie konnte nicht geprüft werden"
	textDigest       = "Die Kopie stimmt nicht mit dem Original überein"
	textCommit       = "Der Server konnte auf dem Ziel-Node nicht eingerichtet werden"
	textStart        = "Der Server ist auf dem Ziel-Node nicht gestartet"
	textStartWarn    = "Der Server ist umgezogen, hat beim Start auf dem Ziel-Node aber einen Fehler gemeldet"
	textRestarted    = "Das Dashboard wurde während des Umzugs neu gestartet"
	textSave         = "Der Stand des Umzugs konnte nicht gespeichert werden"
	textMovedWarn    = "Der Umzug wurde abgeschlossen, ohne den Quell-Node zu erreichen"
	textOwedUnlock   = "Das Original ist auf dem Quell-Node noch gesperrt und wird entsperrt, sobald er wieder erreichbar ist"
	textSuperseded   = "Das Original auf dem Quell-Node bleibt gesperrt, weil der Server inzwischen auf einem anderen Node ist"
	textSettle       = "Es wird noch geprüft, ob das Original entsperrt bleibt"
	textMoved        = "Das Original konnte noch nicht als umgezogen markiert werden"
	textGrants       = "Die Zugriffsrechte konnten noch nicht übertragen werden"
	textFinish       = "Der Umzug konnte auf dem Ziel-Node noch nicht abgeschlossen werden"
	textAbort        = "Die Kopie auf dem Ziel-Node konnte noch nicht entfernt werden"
	textUnlock       = "Das Original konnte noch nicht entsperrt werden"
	textLeftovers    = "Reste der Kopie auf dem Ziel-Node konnten nicht entfernt werden"
	textNotRestarted = "Das Original ist entsperrt, sein Start wurde aber nicht bestätigt"
	textTwice        = "Das Original wurde schon entsperrt, deshalb können jetzt zwei Kopien laufen"
	textReleased     = "Der Umzug wurde aufgegeben, das Original wird wieder verwendet"
)

// Errors of the user's requests.
var (
	ErrUnknownJob        = errors.New("Diesen Umzug gibt es nicht")
	ErrInvalid           = errors.New("Für den Umzug fehlen gültige Angaben zu Server, Ziel-Node oder Port")
	ErrActive            = errors.New("Dieser Server zieht bereits um")
	ErrTooLate           = errors.New("Der Umzug kann nicht mehr abgebrochen werden")
	ErrDecided           = errors.New("Über die alte Kopie dieses Umzugs kann nicht oder nicht mehr entschieden werden")
	ErrBusy              = errors.New("Für diesen Umzug läuft bereits eine Aktion")
	ErrNotReleasable     = errors.New("Der Umzug läuft noch und wird von selbst fortgesetzt")
	ErrTargetMissing     = errors.New("Der Server wurde auf dem Ziel-Node nicht gefunden, deshalb bleibt die alte Kopie erhalten")
	ErrTargetReplaced    = errors.New("Auf dem Ziel-Node ist jetzt ein anderer Server mit demselben Namen, deshalb ist die alte Kopie vielleicht die einzige")
	ErrTargetUnreachable = errors.New("Der Ziel-Node ist nicht erreichbar")
	ErrSourceUnreachable = errors.New("Der Quell-Node ist nicht erreichbar")
	ErrTwoCopies         = errors.New("Das Original ist noch gesperrt, weil der Server auch auf einem anderen Node laufen kann")
	ErrTargetHasServer   = errors.New("Der Server ist auf dem Ziel-Node vorhanden, deshalb bleibt das Original gesperrt")
	ErrNotConfirmed      = errors.New("Es ist nicht sicher, ob die Kopie auf dem Ziel-Node vollständig ist, deshalb wird die alte Kopie nicht gelöscht")
	ErrNotOldCopy        = errors.New("Der Server auf dem Quell-Node ist nicht die alte Kopie dieses Umzugs")
	ErrClosed            = errors.New("Das Dashboard wird gerade beendet")

	errNoNode = errors.New("Der Node ist nicht eingerichtet")
)

// Texts lists every sentence of this package that is shown to users, for the translation check.
func Texts() []string {
	out := []string{textSource, textCheck, textBlocked, textPrepare, textLock, textExport, textImport, textVerify, textDigest,
		textCommit, textStart, textStartWarn, textRestarted, textSave, textMovedWarn, textOwedUnlock, textSuperseded, textSettle, textMoved, textGrants, textFinish, textAbort, textUnlock,
		textLeftovers, textNotRestarted, textTwice, textReleased}
	for _, err := range []error{ErrUnknownJob, ErrInvalid, ErrActive, ErrTooLate, ErrDecided, ErrBusy, ErrNotReleasable, ErrTargetMissing, ErrTargetReplaced,
		ErrTargetUnreachable, ErrSourceUnreachable, ErrTwoCopies, ErrTargetHasServer, ErrNotConfirmed, ErrNotOldCopy, ErrClosed, errNoNode} {
		out = append(out, err.Error())
	}
	return out
}

// Translate renders Job.Error, Job.Waiting or an error of the Runner with tr, which translates one fixed text and
// returns unknown ones, such as the message of a node, unchanged.
func Translate(s string, tr func(string) string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if l == "" {
			continue
		}
		msg, detail, ok := strings.Cut(l, ": ")
		if lines[i] = tr(msg); ok {
			lines[i] += ": " + tr(detail)
		}
	}
	return strings.Join(lines, "\n")
}

// Brief reduces Job.Error, Job.Waiting or an error of the Runner to the fixed sentences. The details can contain
// addresses and paths of the nodes, which are not meant for everyone.
func Brief(s string) string {
	known, out := Texts(), []string(nil)
	for l := range strings.SplitSeq(s, "\n") {
		if msg, _, _ := strings.Cut(l, ": "); slices.Contains(known, msg) {
			out = append(out, msg)
		}
	}
	return strings.Join(out, "\n")
}

func text(msg string, err error) string {
	if err == nil {
		return msg
	}
	return msg + ": " + err.Error()
}

// failure is an error with the sentence that explains it to the user.
type failure struct {
	msg string
	err error
}

func (f failure) Error() string { return text(f.msg, f.err) }
func (f failure) Unwrap() error { return f.err }

// stuck is ErrNotReleasable with the reason why the job does not get on.
type stuck string

func (s stuck) Error() string { return string(s) }
func (s stuck) Unwrap() error { return ErrNotReleasable }

// addLine appends another message to Error. A message is one line, so that dropLine finds all of it.
func addLine(s, line string) string {
	line = strings.ReplaceAll(line, "\n", " ")
	if s == "" || line == "" {
		return s + line
	}
	return s + "\n" + line
}

// dropLine removes the messages that begin with the sentence msg.
func dropLine(s, msg string) string {
	lines := slices.DeleteFunc(strings.Split(s, "\n"), func(l string) bool { return l == msg || strings.HasPrefix(l, msg+": ") })
	return strings.Join(lines, "\n")
}

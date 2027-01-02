package extension

import (
	"strings"

	"github.com/open-conduit/open-conduit/domain"
)

// SourceUnheardNote tells an agent, in Markdown, that its Work won't hear about
// something it followed any more, from the domain.TypeSourceUnheard Event that
// says so. It is empty for any other.
func SourceUnheardNote(e domain.Event) string {
	u, ok := domain.SourceUnheardOf(e)
	if !ok || len(u.Items) == 0 {
		return ""
	}
	items := make([]string, len(u.Items))
	for i, item := range u.Items {
		items[i] = "`" + item + "`"
	}
	return "### You won't hear about " + strings.Join(items, ", ") + " any more\n\n" + u.Reason +
		" Don't wait for news of it: none will come. If someone is waiting on you for it, tell them so, and that they need to follow it themselves or ask whoever runs Open Conduit here. Everything else about this Work goes on as before."
}

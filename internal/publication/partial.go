package publication

import (
	"fmt"
	"strings"

	"github.com/orpheus-agents/orpheus-github-pr-review/internal/protocol"
	"github.com/orpheus-agents/orpheus-github-pr-review/internal/review"
)

type Options struct {
	Success  string
	Language string
}

func partialBody(bundle protocol.Bundle, language string, available int) string {
	for n := min(len(bundle.Blocked), 10); n > 0; n-- {
		if body := renderPartial(bundle, language, n); len(body) <= available {
			return body
		}
	}
	// Preserve both counts and a retry instruction even when only a short warning fits.
	// The publisher rejects the review if this minimum exceeds the platform limit.
	return fmt.Sprintf(review.Localize(language,
		"⚠️ Review incomplete. Findings: %d. Unfinished checks: %d. Request review again.",
		"⚠️ Неполное ревью. Замечаний %d. Проверок осталось %d. Повторите ревью."),
		len(bundle.Confirmed), len(bundle.Blocked))
}

func renderPartial(bundle protocol.Bundle, language string, limit int) string {
	text := func(en, ru string) string { return review.Localize(language, en, ru) }
	var body strings.Builder
	count := len(bundle.Confirmed)
	body.WriteString(text("⚠️ **Review incomplete.** ", "⚠️ **Ревью неполное.** "))
	if count == 0 {
		body.WriteString(text("No findings confirmed.", "Подтверждённых замечаний нет."))
	} else {
		fmt.Fprintf(&body, text("Confirmed findings: %d.", "Подтверждённых замечаний — %d."), count)
	}
	body.WriteString(text("\n\nUnfinished checks\n", "\n\nНезавершённые проверки\n"))
	for _, check := range bundle.Blocked[:limit] {
		summary := check.Summary
		if summary == "" {
			summary = text("One required check could not be completed.", "Одну из обязательных проверок не удалось завершить.")
		}
		body.WriteString("- ")
		// Escape Markdown punctuation, references and entities in the public line.
		for _, r := range summary {
			if strings.ContainsRune("\\`*_[]()~!#&$|^{}:+-=", r) {
				body.WriteByte('\\')
			}
			body.WriteRune(r)
		}
		body.WriteByte('\n')
	}
	if more := len(bundle.Blocked) - limit; more > 0 {
		fmt.Fprintf(&body, text("\nAdditional unfinished checks: %d.\n", "\nДругих незавершённых проверок — %d.\n"), more)
	}
	body.WriteString(text("\nRequest another review once the checks can run.", "\nПосле устранения препятствий запросите ревью повторно."))
	return body.String()
}

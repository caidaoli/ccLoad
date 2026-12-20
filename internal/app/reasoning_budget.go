package app

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

/**
 * @brief Entries sharing a byte budget. Task anchors point into the conversation.
 */
type reasoningGroup []*reasoningEntry

/**
 * @brief Charge labels, separators and a readable minimum for new entries.
 * @param budget Available bytes.
 * @return Number of consecutive entries that fit.
 * @return Bytes left after paying for the accepted entries.
 * @note Records quotas only for the accepted prefix. Already reserved entries cost nothing.
 */
func (g reasoningGroup) reserve(budget int) (int, int) {
	for i, e := range g {
		if e.limit > 0 {
			continue
		}
		minimum := reasoningMinExcerptBytes
		if e.instruction {
			minimum += len("…")
		}
		body := min(len(e.text), minimum)
		cost := len(e.toolLabel) + len(e.role) + len(": ") + body + len("\n\n")
		if cost > budget {
			return i, budget
		}
		e.limit = body
		budget -= cost
	}
	return len(g), budget
}

/**
 * @brief Share extra bytes up to a common ceiling without reducing any reservation.
 * @param budget Remaining bytes, excluding previously charged headers and bodies.
 * @param ceiling Largest desired body in this round.
 * @return Unused bytes after raising the quotas.
 * @note Mutates quotas only. A short message leaves room for longer siblings.
 */
func (g reasoningGroup) grow(budget, ceiling int) int {
	limit := sort.Search(ceiling, func(n int) bool {
		left := budget
		for _, e := range g {
			left -= max(0, min(len(e.text), n+1)-e.limit)
			if left < 0 {
				return true
			}
		}
		return false
	})
	for _, e := range g {
		extra := max(0, min(len(e.text), limit)-e.limit)
		e.limit += extra
		budget -= extra
	}
	return budget
}

/**
 * @brief Plan task, instruction and exchange quotas before taking any excerpts.
 * @param entries Projected messages in conversation order.
 * @param modelStart One-based index of the first model output, zero if absent.
 * @return UTF-8 conversation including every label and separator within 24 KiB.
 * @note Consumes entries by updating labels and quotas.
 */
func truncateReasoningContext(entries []reasoningEntry, modelStart int) string {
	const marker = "[context truncated; conversation tail follows]\n"
	var pre, middle, reminders, conversation reasoningGroup
	first, last, delegated, followup := -1, -1, -1, -1
	for i := range entries {
		e := &entries[i]
		if len(e.parts) > 0 {
			for j := range e.parts {
				part := &e.parts[j]
				part.text = maskReasoningPayload(part.text)
				part.joined = j > 0
				conversation = append(conversation, part)
			}
			continue
		}
		if e.instruction {
			switch {
			case modelStart == 0 || i+1 < modelStart:
				pre = append(pre, e)
			case e.role == "system" || e.role == "developer":
				middle = append(middle, e)
			default:
				reminders = append(reminders, e)
			}
			continue
		}
		if e.task {
			if first < 0 {
				first = len(conversation)
			}
			last = len(conversation)
		}
		if e.delegated {
			if delegated < 0 {
				delegated = len(conversation)
			}
			followup = len(conversation)
		}
		conversation = append(conversation, e)
	}

	if first < 0 {
		first, last = delegated, followup
	}
	// Every entry pays a trailing separator. The final one isn't emitted.
	budget := reasoningContextMaxBytes - len(marker)
	if len(conversation) > 0 {
		budget += len("\n\n")
	}
	var anchors []int
	if first >= 0 {
		anchors = append(anchors, first)
		conversation[first].role = "original task / latest user request"
		if first != last {
			anchors = append(anchors, last)
			conversation[first].role = "original task"
			conversation[last].role = "latest user request"
		}
	}
	for _, i := range anchors {
		e := conversation[i]
		e.limit = min(len(e.text), reasoningExcerptBytes)
		budget -= len(e.role) + len(": ") + e.limit + len("\n\n")
	}

	// A long preamble can consume every spare byte. Protect one recent
	// developer or system update inside the existing instruction allowance.
	slices.Reverse(middle)
	slices.Reverse(reminders)
	_, left := middle[:min(1, len(middle))].reserve(reasoningExcerptBytes)
	preCount, left := pre.reserve(left)
	left = pre[:preCount].grow(left, reasoningExcerptBytes)
	n, left := middle.reserve(left)
	left = middle[:n].grow(left, reasoningExcerptBytes)
	budget -= reasoningExcerptBytes - left

	start, notice, budget := conversation.tail(budget, last)
	var head reasoningGroup
	for _, i := range anchors {
		if i < start {
			head = append(head, conversation[i])
		}
	}
	head = append(head, pre[:preCount]...)
	tail := conversation[start:]
	budget = slices.Concat(head, tail).grow(budget, reasoningContextMaxBytes)
	// Once the selected material is complete, admit further preamble rules
	// before using any remaining space for later updates.
	if preCount < len(pre) {
		rest := pre[preCount:]
		n, left = rest.reserve(budget)
		budget = rest[:n].grow(left, reasoningContextMaxBytes)
		head = append(head, rest[:n]...)
	}
	for _, pool := range []reasoningGroup{middle, reminders} {
		n, left = pool.reserve(budget)
		budget = pool[:n].grow(left, reasoningContextMaxBytes)
		for _, e := range slices.Backward(pool[:n]) {
			head = append(head, e)
		}
	}

	var out strings.Builder
	write := func(e *reasoningEntry) {
		out.WriteString(e.toolLabel)
		out.WriteString(e.role)
		out.WriteString(": ")
		if e.instruction && e.limit < len(e.text) {
			out.WriteString(truncateUTF8(e.text, e.limit-len("…")))
			out.WriteString("…")
		} else {
			out.WriteString(abridgeReasoningText(e.text, e.limit))
		}
	}
	for _, e := range head {
		write(e)
		out.WriteString("\n\n")
	}
	out.WriteString(marker)
	out.WriteString(notice)
	for i, e := range tail {
		if i > 0 {
			out.WriteString("\n\n")
		}
		write(e)
	}
	return out.String()
}

/**
 * @brief Select complete exchanges, allowing a partial latest batch even after a user follow-up.
 * @param budget Remaining conversation bytes after reserving tasks and instructions.
 * @param lastTask Index of the latest task, or -1 if absent.
 * @return Index of the first retained entry.
 * @return Notice about omitted entries and failures, empty if no batch was split.
 * @return Remaining bytes for restoring abridged messages.
 * @note Updates quotas in the selected suffix. Task anchors have already paid their full initial cost.
 */
func (g reasoningGroup) tail(budget, lastTask int) (int, string, int) {
	latest := len(g)
	if lastTask > 0 && lastTask == latest-1 && reasoningResultRole(g[lastTask-1].role) {
		// The follow-up is already reserved. Grow it alongside the batch,
		// so even a long follow-up cannot displace the last result.
		latest--
	}
	end := latest
	for end > 0 {
		start := g[:end].exchangeStart()
		group := g[start:end]
		n, left := group.reserve(budget)
		if n < len(group) {
			if end != latest {
				break
			}
			// Replan the partial batch from its most recent result, including
			// the omission notice in the minimum cost.
			failed := 0
			for _, e := range group {
				e.limit = 0
				if e.failed {
					failed++
				}
			}
			notice := fmt.Sprintf("[omitted %d entries, %d failed]\n", len(group), failed)
			for i, e := range slices.Backward(group) {
				accepted, remaining := group[i : i+1].reserve(budget - len(notice))
				if accepted == 0 {
					return start + i + 1, notice, budget - len(notice)
				}
				budget = remaining + len(notice)
				if e.failed {
					failed--
				}
				notice = fmt.Sprintf("[omitted %d entries, %d failed]\n", i, failed)
			}
		}
		ceiling := reasoningExcerptBytes
		if end == latest {
			ceiling = reasoningContextMaxBytes
			group = g[start:]
		}
		budget = group.grow(left, ceiling)
		end = start
	}
	return end, "", budget
}

/**
 * @brief Locate the last message or contiguous batch of calls and results.
 * @return Start index within a nonempty conversation.
 */
func (g reasoningGroup) exchangeStart() int {
	i := len(g)
	for i > 0 && reasoningResultRole(g[i-1].role) {
		i--
	}
	hasResults := i < len(g)
	if !hasResults || i > 0 && g[i-1].role == "assistant" {
		i--
	}
	for i > 0 && (g[i].joined || hasResults && reasoningCallRole(g[i-1].role)) {
		i--
	}
	return i
}

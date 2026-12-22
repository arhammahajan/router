// Lossy destination fitting.
//
// CheckRepresentable refuses a generation the client dialect cannot carry
// exactly. A lossy provider prefers the closest rendering over a failed
// request, so these helpers move a validated generation onto what the
// destination can say before that gate runs. The generated text, the tool
// calls and the usage totals always survive; only a distinction or a
// breakdown is lost.
package protocol

// fitResponse returns the closest generation dest can represent. It
// changes nothing unless the source was decoded under the lossy policy.
func fitResponse(resp Response, dest Dialect) Response {
	if !resp.Lossy {
		return resp
	}
	resp.Usage = fitUsage(resp.Usage, resp.Source, dest)
	resp.Finish = fitFinish(resp.Finish, resp.Source, dest)
	calls, refusals, texts := 0, 0, 0
	for _, item := range resp.Items {
		switch item.(type) {
		case ToolCallItem, CustomCallItem:
			calls++
		case RefusalItem:
			refusals++
		case TextItem:
			texts++
		}
	}
	switch dest {
	case DialectGemini:
		if refusals > 0 {
			resp.Items = refusalsAsText(resp.Items)
			if resp.Finish.Kind == FinishStop && calls == 0 {
				resp.Finish.Kind = FinishContentFilter
			}
		}
	case DialectAnthropic:
		if refusals > 0 && texts == 0 && calls == 0 && resp.Finish.Kind == FinishStop {
			resp.Finish.Kind = FinishRefusal
		}
	case DialectChat:
		// One message holds one text and its calls, so text always reads
		// before the calls and a refusal beside calls is ordinary text.
		if calls > 0 {
			ordered := make([]ResponseItem, 0, len(resp.Items))
			var after []ResponseItem
			for _, item := range refusalsAsText(resp.Items) {
				if _, ok := item.(TextItem); ok {
					ordered = append(ordered, item)
				} else {
					after = append(after, item)
				}
			}
			resp.Items = append(ordered, after...)
		}
	case DialectResponses:
		if resp.Finish.Kind == FinishToolCalls && calls == 0 && resp.MalformedTools == 0 {
			resp.Finish.Kind = FinishStop
		}
	}
	return resp
}

func refusalsAsText(items []ResponseItem) []ResponseItem {
	out := make([]ResponseItem, len(items))
	for i, item := range items {
		if refusal, ok := item.(RefusalItem); ok {
			item = TextItem(refusal)
		}
		out[i] = item
	}
	return out
}

func fitFinish(finish Finish, source, dest Dialect) Finish {
	if dest == DialectGemini && finish.Kind == FinishRefusal {
		finish.Kind = FinishContentFilter
	}
	if source == DialectAnthropic && dest == DialectResponses && finish.Raw == "stop_sequence" {
		finish.Raw = "end_turn"
	}
	return finish
}

// fitUsage removes breakdowns dest has no counter for. Every one of them
// is a share of a total that is still reported.
func fitUsage(u ResponseUsage, source, dest Dialect) ResponseUsage {
	u.ToolUsePrompt = nil
	switch dest {
	case DialectChat, DialectGemini:
		if source != DialectAnthropic {
			u.CacheCreation = nil
		}
	case DialectAnthropic:
		if u.CacheCreation != nil && u.CacheRead != nil && u.Prompt != nil && *u.CacheCreation > *u.Prompt-*u.CacheRead {
			u.CacheCreation = nil
		}
	}
	if dest == DialectAnthropic || dest == DialectGemini {
		u.TextTokens = nil
	}
	return u
}

// fitEvent is fitResponse for one stream event. Ordering and item-count
// rules apply to the terminal summary, which the encoders fit whole.
func fitEvent(ev ResponseEvent, source, dest Dialect) ResponseEvent {
	switch v := ev.(type) {
	case ResponseStart:
		if v.InitialUsage != nil {
			usage := fitUsage(*v.InitialUsage, source, dest)
			v.InitialUsage = &usage
		}
		return v
	case UsageEvent:
		v.Usage = fitUsage(v.Usage, source, dest)
		return v
	}
	return ev
}

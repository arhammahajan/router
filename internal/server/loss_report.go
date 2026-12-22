package server

import (
	"net/http"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/transport"
)

const lossHeaderName = "X-Model-Router-Loss"

// lossReport collects what a translated route loses: the request losses
// known before upstream I/O plus whatever the upstream response carried
// that the client dialect cannot express.
type lossReport struct {
	request []protocol.Loss
	relaxed []*protocol.ResponseRelaxer
	// reported counts the losses already in the response header; -1 until
	// a success response sets it.
	reported int
}

func newLossReport(request []protocol.Loss) *lossReport {
	return &lossReport{request: request, reported: -1}
}

// relaxUpstream prepares a successful translated-route result for the
// strict source decoders. On lossy providers it removes unrepresentable
// response extras, from res.Body in place or from res.Stream as it is
// read; strict providers keep the exact upstream bytes and their refusal.
func relaxUpstream(p *config.Provider, dialect string, res *transport.Result, request []protocol.Loss, lim protocol.Limits) *lossReport {
	report := newLossReport(request)
	if p.IsLossy() {
		report.relax(dialect, res, lim)
	}
	return report
}

// responseSource names the response decoder of each upstream dialect.
var responseSource = map[string]protocol.Dialect{
	config.DialectOpenAIChat:      protocol.DialectChat,
	config.DialectOpenAIResponses: protocol.DialectResponses,
	config.DialectAnthropic:       protocol.DialectAnthropic,
	config.DialectGemini:          protocol.DialectGemini,
}

func (l *lossReport) relax(dialect string, res *transport.Result, lim protocol.Limits) {
	relaxer := protocol.NewResponseRelaxer(responseSource[dialect], lim)
	l.relaxed = append(l.relaxed, relaxer)
	if res.Stream == nil {
		res.Body = relaxer.JSON(res.Body)
		return
	}
	// Only Gemini answers a stream request with a JSON array; any other
	// encoding is refused by the translated handlers before it is read.
	array := upstreamMediaType(res.Header.Get("Content-Type")) == "application/json"
	res.Stream = relaxer.Stream(res.Stream, array)
}

func (l *lossReport) losses() []protocol.Loss {
	all := append([]protocol.Loss(nil), l.request...)
	for _, relaxer := range l.relaxed {
		all = append(all, relaxer.Losses()...)
	}
	return protocol.BoundLosses(all)
}

// set writes the losses known so far to the response header.
func (l *lossReport) set(w http.ResponseWriter) {
	if l == nil {
		return
	}
	losses := l.losses()
	l.reported = len(losses)
	if len(losses) > 0 {
		w.Header().Set(lossHeaderName, protocol.EncodeLosses(losses))
	}
}

// trailer reports losses met after a stream committed its headers. HTTP
// trailers are the only place left for them; clients that ignore trailers
// see the ordinary stream.
func (l *lossReport) trailer(w http.ResponseWriter) {
	if l.reported < 0 {
		return
	}
	if losses := l.losses(); len(losses) > l.reported {
		w.Header().Set(http.TrailerPrefix+lossHeaderName, protocol.EncodeLosses(losses))
	}
}

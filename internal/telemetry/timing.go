package telemetry

import (
	"fmt"
	"strings"
	"time"
)

type timingSpan struct {
	name string
	desc string
	dur  time.Duration
	hasD bool
}

// ServerTiming accumulates latency spans and formats the HTTP Server-Timing header.
type ServerTiming struct {
	spans []timingSpan
}

func (s *ServerTiming) Add(name, desc string, dur time.Duration) {
	s.spans = append(s.spans, timingSpan{name: name, desc: desc, dur: dur, hasD: true})
}

func (s *ServerTiming) AddDesc(name, desc string) {
	s.spans = append(s.spans, timingSpan{name: name, desc: desc})
}

func (s *ServerTiming) Header() string {
	if len(s.spans) == 0 {
		return ""
	}
	parts := make([]string, 0, len(s.spans))
	for _, sp := range s.spans {
		var b strings.Builder
		b.WriteString(sp.name)
		if sp.desc != "" {
			fmt.Fprintf(&b, `;desc="%s"`, sp.desc)
		}
		if sp.hasD {
			fmt.Fprintf(&b, `;dur=%.2f`, float64(sp.dur.Microseconds())/1000.0)
		}
		parts = append(parts, b.String())
	}
	return strings.Join(parts, ", ")
}

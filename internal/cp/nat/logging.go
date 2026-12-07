// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// nat/logging (ADR 0062 point 12; design/cgnat.md, the fourth section's
// tree): the observation domain id and the retention, and the
// collectors the exporter sends to. The verifier refuses the shapes the
// types cannot (reading 4's source-address, the UDP and TCP leaves that
// contradict their transport, a domain id missing while a collector
// exists, two collectors on one endpoint); the reconciler hands the
// exporter the committed set on every commit and tells the event log
// whether anything is listening.

var (
	loggingPath   = config.MustParsePath("/nat/logging")
	collectorList = config.MustParsePath("/nat/logging/collectors/collector")
	staticsPath   = config.MustParsePath("/nat/static-mappings")
	staticList    = config.MustParsePath("/nat/static-mappings/static-mapping")
)

// LoggingConfig is nat/logging as committed, decoded for the exporter.
type LoggingConfig struct {
	ObservationDomainID uint32
	Retention           time.Duration
	Collectors          []Collector
}

// Collector is one nat/logging/collectors/collector as committed.
type Collector struct {
	Name          string
	Address       netip.Addr
	Port          uint16
	Transport     string // UDP or TCP
	SourceAddress netip.Addr
	// TemplateRefresh is rfc7011 8.4's interval (UDP); ReconnectInterval
	// rfc7011 10.4.4's (TCP).
	TemplateRefresh   time.Duration
	ReconnectInterval time.Duration
}

// Endpoint is the collector's dial address.
func (c Collector) Endpoint() string { return netip.AddrPortFrom(c.Address, c.Port).String() }

// loggingTree is the running tree's nat/logging as JSON decodes it.
type loggingTree struct {
	Config struct {
		ObservationDomainID *uint32 `json:"observation-domain-id"`
		Retention           uint32  `json:"retention"`
	} `json:"config"`
	Collectors struct {
		Collector []struct {
			Config struct {
				Name              string `json:"name"`
				Address           string `json:"address"`
				Port              uint32 `json:"port"`
				Transport         string `json:"transport"`
				SourceAddress     string `json:"source-address"`
				TemplateRefresh   uint32 `json:"template-refresh"`
				ReconnectInterval uint32 `json:"reconnect-interval"`
			} `json:"config"`
		} `json:"collector"`
	} `json:"collectors"`
}

// The schema's defaults for the leaves whose container may be absent.
const (
	defaultCollectorPort     = 4739  // rfc7011 10.1
	defaultRetention         = 86400 // reading 5: a day
	defaultReconnectInterval = 60    // rfc7011 10.4.4's floor on the default
)

func decodeLogging(t *config.Tree) (loggingTree, error) {
	var cfg loggingTree
	if err := t.Decode(loggingPath, &cfg); err != nil && !errors.Is(err, config.ErrNoNode) && !errors.Is(err, config.ErrNoSchemaNode) { // covskip: the only decode failures on this path are the two handled here
		return cfg, err
	}
	slices.SortFunc(cfg.Collectors.Collector, func(a, b struct {
		Config struct {
			Name              string `json:"name"`
			Address           string `json:"address"`
			Port              uint32 `json:"port"`
			Transport         string `json:"transport"`
			SourceAddress     string `json:"source-address"`
			TemplateRefresh   uint32 `json:"template-refresh"`
			ReconnectInterval uint32 `json:"reconnect-interval"`
		} `json:"config"`
	}) int {
		return strings.Compare(a.Config.Name, b.Config.Name)
	})
	return cfg, nil
}

// Logging is the committed nat/logging as the exporter takes it. The
// verifier accepted the tree, so every address parses.
func Logging(t *config.Tree) (LoggingConfig, error) {
	cfg, err := decodeLogging(t)
	if err != nil { // covskip: decode only fails in the marked way
		return LoggingConfig{}, err
	}
	out := LoggingConfig{Retention: time.Duration(orDefault(cfg.Config.Retention, defaultRetention)) * time.Second}
	if cfg.Config.ObservationDomainID != nil {
		out.ObservationDomainID = *cfg.Config.ObservationDomainID
	}
	for _, c := range cfg.Collectors.Collector {
		cc := c.Config
		col := Collector{Name: cc.Name, Port: uint16(orDefault(cc.Port, defaultCollectorPort)), Transport: cc.Transport,
			TemplateRefresh:   time.Duration(cc.TemplateRefresh) * time.Second,
			ReconnectInterval: time.Duration(orDefault(cc.ReconnectInterval, defaultReconnectInterval)) * time.Second}
		col.Address, _ = netip.ParseAddr(cc.Address)
		if cc.SourceAddress != "" {
			col.SourceAddress, _ = netip.ParseAddr(cc.SourceAddress)
		}
		out.Collectors = append(out.Collectors, col)
	}
	return out, nil
}

// verifyLogging (osvbng:validate "nat-logging") refuses at commit what the
// types do not (design/cgnat.md, the fourth section's "What the
// verifier refuses at commit"): a collector list without the
// observation domain id (rfc7011 3.1, rfc8158 5.1: the id a collector
// tells this CP apart by, the operator's), a UDP collector without
// template-refresh (rfc7011 8.4's MUST) or with reconnect-interval, a
// TCP collector with template-refresh (a value that would be ignored,
// the username-format stance), two collectors on one endpoint, and a
// source address of the other family than the collector's.
func verifyLogging(t *config.Tree) error {
	cfg, err := decodeLogging(t)
	if err != nil { // covskip: decode only fails in the marked way
		return err
	}
	if len(cfg.Collectors.Collector) == 0 {
		return nil
	}
	if cfg.Config.ObservationDomainID == nil {
		return errors.New("nat logging: a collector is configured and observation-domain-id is unset (rfc7011 3.1: the id the collector tells this CP apart by)")
	}
	type endpoint struct {
		addr      string
		port      uint32
		transport string
	}
	seen := map[endpoint]string{}
	for _, c := range cfg.Collectors.Collector {
		cc := c.Config
		addr, err := netip.ParseAddr(cc.Address)
		if err != nil { // covskip: vt:ip-address admits only what ParseAddr parses
			return fmt.Errorf("collector %s: address %q: %w", cc.Name, cc.Address, err)
		}
		udp := identity(cc.Transport, "UDP")
		switch {
		case udp && cc.TemplateRefresh == 0:
			return fmt.Errorf("collector %s: transport UDP needs template-refresh (rfc7011 8.4: templates are retransmitted at a configurable interval)", cc.Name)
		case udp && cc.ReconnectInterval != 0:
			return fmt.Errorf("collector %s: reconnect-interval is set under transport UDP, a value that would be ignored", cc.Name)
		case !udp && cc.TemplateRefresh != 0:
			return fmt.Errorf("collector %s: template-refresh is set under transport TCP, a value that would be ignored (rfc7011 8: templates are sent once per connection)", cc.Name)
		}
		// Both leaves are vt:ipv4-address, so the families agree.
		if cc.SourceAddress != "" {
			if _, err := netip.ParseAddr(cc.SourceAddress); err != nil { // covskip: as the address above
				return fmt.Errorf("collector %s: source-address %q: %w", cc.Name, cc.SourceAddress, err)
			}
		}
		ep := endpoint{addr.String(), orDefault(cc.Port, defaultCollectorPort), strings.ToUpper(transportName(cc.Transport))}
		if other, dup := seen[ep]; dup {
			return fmt.Errorf("collector %s: %s port %d over %s is also collector %s's", cc.Name, ep.addr, ep.port, ep.transport, other)
		}
		seen[ep] = cc.Name
	}
	return nil
}

// transportName strips a module prefix from an identityref's lexical.
func transportName(lexical string) string {
	if i := strings.LastIndex(lexical, ":"); i >= 0 {
		return lexical[i+1:]
	}
	return lexical
}

// loggingReconciler hands the exporter the committed collectors on every
// commit and turns the event log on while any exists (CGN-77: the
// collector list survives restarts because it is the committed tree).
type loggingReconciler struct {
	exporter *Exporter
	recorder *Recorder
}

func (r *loggingReconciler) Name() string  { return "nat-logging" }
func (r *loggingReconciler) Priority() int { return 1 }

func (r *loggingReconciler) Reconcile(_ context.Context, committed *config.Tree) (int, error) {
	cfg, err := Logging(committed)
	if err != nil { // covskip: decode only fails in the marked way
		return 0, err
	}
	n := r.exporter.Configure(cfg)
	// The pools reconciled before the collectors (priority 0): a
	// deterministic pool's configuration record written while the log
	// was off goes now.
	r.recorder.Export()
	return n, nil
}

// loggingProvider serves /nat/logging's state: the config leaves applied
// and each collector's run (connected, the cursor, the sequence, the
// counters).
type loggingProvider struct{ x *Exporter }

func (loggingProvider) Prefix() config.Path { return loggingPath }

func (p loggingProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	states := p.x.States()
	var errs []error
	for _, entry := range v.Entries(collectorList) {
		name := entry[len(entry)-1].Keys["name"]
		st, ok := states[name]
		if !ok {
			continue
		}
		obj := map[string]any{
			"connected": st.Connected, "cursor": st.Cursor, "sequence": st.Sequence,
			"records-sent": st.RecordsSent, "messages-sent": st.MessagesSent, "templates-sent": st.TemplatesSent,
			"dropped": st.Dropped, "suppressed": st.Suppressed, "send-errors": st.SendErrors, "reconnects": st.Reconnects,
		}
		if !st.LastExport.IsZero() {
			obj["last-export"] = uint64(st.LastExport.UnixNano())
		}
		errs = append(errs, v.Merge(append(append(config.Path(nil), entry...), config.Elem{Name: "state"}), obj))
	}
	return errors.Join(errs...)
}

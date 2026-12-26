package management

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"briard.io/tether/internal/build"
	"briard.io/tether/internal/family"
	"briard.io/tether/internal/pipe"
)

// ReportInterval is how often the whole card goes into the log. Often enough that a support
// conversation can look back at what an hour ago was like, rare enough not to bury the lines
// that mean something happened.
const ReportInterval = 15 * time.Minute

// Card is the report card: what tether has done and what it currently believes, as one
// snapshot. It exists for failure class 4 — when the fault is really the dongle or the RF,
// these are the numbers that exonerate the transport rather than leaving it the suspect.
//
// This is a published shape. `tether status` renders it and briard reads it directly, so a
// field may be added but not repurposed or removed. Times are absolute rather than ages: a
// reader can subtract, and an age computed here would be stale by the time it is read.
type Card struct {
	// Version is which build is running — the release and the platform, `v0.1.0 linux/amd64` —
	// because a card pasted into a bug report is only as useful as its answer to "which binary".
	Version string `json:"version,omitempty"`

	StartedAt time.Time `json:"started_at"`
	Now       time.Time `json:"now"`

	RadioType string `json:"radio_type"`

	// Instance is the identity this tether advertises, and Listen the address it serves
	// clients on. They are here because they are what tells two tethers on one host apart —
	// a process id is not something anyone recognises — and because "which coordinator am I
	// talking to" is a question the card should be able to answer on its own. Both are empty
	// until there is a device, since the advertised name says which adapter this is.
	Instance string `json:"instance,omitempty"`
	Listen   string `json:"listen,omitempty"`

	BytesToClient   uint64 `json:"bytes_to_client"`
	BytesFromClient uint64 `json:"bytes_from_client"`

	Client      string    `json:"client,omitempty"`
	Connects    uint64    `json:"client_connects"`
	Takeovers   uint64    `json:"client_takeovers"`
	Disconnects uint64    `json:"client_disconnects"`
	LastEvent   string    `json:"last_event,omitempty"`
	LastEventAt time.Time `json:"last_event_at,omitzero"`

	// RecentTakeovers and Contenders are the takeovers of the last minute and, when more
	// than one host did them, which hosts. Two names here is the canonical bad case for
	// kick-old (INV 4): two clients pointed at one coordinator, displacing each other
	// forever. The cumulative count above cannot show it, because it cannot tell five
	// takeovers in a month from five in half a minute.
	RecentTakeovers uint64   `json:"client_takeovers_recent,omitempty"`
	Contenders      []string `json:"client_contenders,omitempty"`

	// Refused and RefusedHosts are the connections closed because the config's `allow` does not
	// admit the caller, and who made them. They never held the radio, so they are in none of the
	// counts above.
	Refused      uint64   `json:"client_refused,omitempty"`
	RefusedHosts []string `json:"client_refused_hosts,omitempty"`

	// LastDeviceByteAt and LastClientByteAt are what make the byte counts point-in-time. The
	// counts alone say what has happened ever; these say whether it is still happening, which
	// is the difference between "the radio is quiet" and "the radio stopped talking 40 minutes
	// ago while the client kept asking".
	LastDeviceByteAt time.Time `json:"last_device_byte_at,omitzero"`
	LastClientByteAt time.Time `json:"last_client_byte_at,omitzero"`

	DeviceErrors uint64 `json:"device_errors"`

	// DevicePresent is whether tether is holding the adapter right now, and OpenAttempts is
	// how many times it has tried to open one since it started — the first open included, so
	// "1" and "never lost it" are the same reading. They are the pair that makes an outage
	// legible: DeviceErrors says how many times the device went away, OpenAttempts says how
	// hard tether has had to work to get it back, and DevicePresent says whether it is back.
	// Without the last of them a card read during an outage — which is exactly when somebody
	// reads one — would describe a radio that is not there as though it were.
	//
	// DeviceAbsentReason says why there is no adapter, and is empty while there is one. With
	// detection in play, "absent" covers genuinely different situations — none attached
	// yet, two attached and tether refusing to guess between them, one attached that it cannot
	// open — and which of them it is decides what an operator does next.
	DevicePresent      bool   `json:"device_present"`
	OpenAttempts       uint64 `json:"reopen_attempts"`
	DeviceAbsentReason string `json:"device_absent_reason,omitempty"`

	Probe *ProbeReport `json:"probe,omitempty"`

	// Frames is the census, absent for the families it cannot read. Absent and all-zero say
	// different things and must not render alike.
	Frames *FrameCounts `json:"frames,omitempty"`

	// SuspendedMs is how long the adapter has spent in USB runtime suspend *while tether held
	// it*, summed over every open since start, and SuspendedAt when that was last seen to grow.
	// Anything above zero is the "works fine, then dies after N minutes" class caught in the
	// act: a coordinator suspended with its port open cannot announce an inbound frame. Exact on
	// Linux, where the kernel counts it; on Windows, which keeps only the current power state, it
	// is sampled once a probe interval and so exact only to within one. Absent where there is
	// nothing to read — absent and zero say different things.
	SuspendedMs *uint64   `json:"device_suspended_ms,omitempty"`
	SuspendedAt time.Time `json:"device_suspended_at,omitzero"`
}

// ProbeReport is the last thing the radio said, and when. Absent while nothing has asked yet,
// and for the families that have no probe — an absent probe and a failed one mean very
// different things and must not render the same.
type ProbeReport struct {
	At           time.Time `json:"at"`
	OK           bool      `json:"ok"`
	RTTms        float64   `json:"rtt_ms,omitempty"`
	Capabilities uint16    `json:"capabilities,omitempty"`
	Error        string    `json:"error,omitempty"`
}

// Monitor owns everything tether knows about its own health: it runs the probe, keeps the last
// result, and assembles the card. It is the management part, and the only thing that reaches
// across components to build a whole answer.
type Monitor struct {
	pipe    *pipe.Pipe
	census  *Census
	started time.Time

	mu        sync.Mutex
	lastProbe *ProbeReport
	// The device's own state, which no other component can answer for: the pipe knows the
	// device failed, but only the thing reopening it knows whether it has come back.
	//
	// radio is here rather than in the constructor because tether finds its adapter instead of
	// being told where one is, so at startup it may not know — and must still be able to
	// answer `tether status`, since "I am waiting, and here is why" is exactly the answer
	// somebody needs at that moment.
	radio         family.Radio
	devicePresent bool
	instance      string
	listen        string
	openAttempts  uint64
	absence       string
	// restart resets the radio on the adapter now open, and is nil when there is none or no
	// restart is known for it.
	restart func() error

	// The suspend watch. suspended reads the open adapter's cumulative counter and is nil
	// while there is none to read; suspendBase is its last reading, so only growth *during*
	// an open counts — a suspend while nobody held the port is harmless, since the next open
	// resumes it. generation tells a reading taken across a reopen from a current one.
	suspended      func() (time.Duration, error)
	suspendBase    time.Duration
	suspendWatched bool
	suspendTotal   time.Duration
	suspendAt      time.Time
	generation     uint64
}

// NewMonitor returns a Monitor over an already-running pipe. census may be nil, and is the same
// one handed to pipe.New as its observer — it has to exist before the pipe does, which is why
// the caller makes it rather than this.
func NewMonitor(p *pipe.Pipe, census *Census) *Monitor {
	return &Monitor{pipe: p, census: census, started: time.Now()}
}

// Serving records what this tether is advertising and where, so the card can say which
// coordinator it is. Told rather than constructed with, for the same reason the radio is: the
// advertised name carries the adapter, and tether may be waiting for one to be plugged in.
func (m *Monitor) Serving(instance, listen string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.instance, m.listen = instance, listen
}

// Probe asks the radio now and records the answer. It is the on-demand half of the liveness
// probe; the supervision loop drives the periodic half.
//
// pipe.ErrBusy is returned unrecorded: a client holds the device, so nothing was learned, and
// writing "unknown" over a good answer from a minute ago would lose the one fact worth having.
func (m *Monitor) Probe() (Result, error) {
	result, err := ping(m.pipe)
	if errors.Is(err, pipe.ErrBusy) {
		return Result{}, err
	}

	report := &ProbeReport{At: time.Now(), OK: err == nil}
	if err != nil {
		report.Error = err.Error()
	} else {
		report.RTTms = float64(result.RTT.Microseconds()) / 1000
		report.Capabilities = result.Capabilities
	}
	m.mu.Lock()
	m.lastProbe = report
	m.mu.Unlock()

	return result, err
}

// DeviceOpened records that tether now holds an adapter, and which radio it turned out to be.
// The radio arrives here rather than at construction because detection is what learns it, and
// detection happens inside the supervision loop.
//
// suspended reads the adapter's cumulative USB suspend counter, and may be nil. Its first
// reading is the baseline: what the counter says at open happened while nobody held the port.
//
// restart resets this adapter's radio, and is nil where it has no reset line to use.
func (m *Monitor) DeviceOpened(radio family.Radio, suspended func() (time.Duration, error), restart func() error) {
	m.census.Adopt(radio)

	var base time.Duration
	if suspended != nil {
		var err error
		if base, err = suspended(); err != nil {
			if !errors.Is(err, errors.ErrUnsupported) {
				log.Printf("management: cannot watch this adapter for USB autosuspend (%v); "+
					"a suspend while tether holds it will go unreported", err)
			}
			suspended = nil
		}
	}

	m.mu.Lock()
	first := m.radio == ""
	changed := !first && m.radio != radio
	m.radio, m.devicePresent, m.absence = radio, true, ""
	m.generation++
	m.suspended, m.suspendBase = suspended, base
	m.suspendWatched = m.suspendWatched || suspended != nil
	m.restart = restart
	m.mu.Unlock()

	// Said when it is learned rather than at startup, and said once: whether this radio has a
	// liveness probe at all is a known gap for two of the three families, and a gap nobody is
	// told about is a silent one.
	if first || changed {
		if radio == family.ZNP {
			log.Printf("management: probing the %s radio while no client is attached", radio)
		} else {
			log.Printf("management: no liveness probe for %s radios; health for this one is "+
				"whatever the link itself shows", radio)
		}
	}
}

// NoDevice records that there is no adapter open, and why. The reason is the entire point: an
// outage with no cause on it is the status line that starts an argument, which is failure class
// 4 in miniature — and with detection in play the causes are genuinely different from each
// other ("none attached yet", "two attached and I will not guess", "permission denied").
func (m *Monitor) NoDevice(reason string) {
	m.mu.Lock()
	m.devicePresent = false
	m.absence = reason
	m.generation++
	m.suspended = nil
	m.restart = nil
	m.mu.Unlock()
}

// checkSuspend reads the suspend counter of the adapter tether holds, and raises the alarm if
// it grew since the last reading. A read that fails is dropped: it means the device is going
// away, which the pipe reports on its own.
func (m *Monitor) checkSuspend() {
	m.mu.Lock()
	read, gen := m.suspended, m.generation
	m.mu.Unlock()
	if read == nil {
		return
	}
	now, err := read()
	if err != nil {
		return
	}

	m.mu.Lock()
	if gen != m.generation {
		m.mu.Unlock()
		return
	}
	grew := now - m.suspendBase
	m.suspendBase = now
	if grew > 0 {
		m.suspendTotal += grew
		m.suspendAt = time.Now()
	}
	total := m.suspendTotal
	m.mu.Unlock()

	if grew > 0 {
		log.Printf("management: USB AUTOSUSPEND — the adapter was suspended for %v while tether "+
			"held it (%v since start); a coordinator asleep under its client cannot announce an "+
			"inbound frame. Something re-enabled runtime power management for it — powertop "+
			"--auto-tune, TLP and laptop-mode-tools are the usual ones; set its power/control "+
			"back to \"on\" and keep that tool off this device",
			grew, total)
	}
}

// CountOpenAttempt records one attempt to open the device, whether or not it worked. Counting
// the successful ones too is what makes the number readable without a second one beside it: a
// tether that has held the same dongle since boot says 1.
func (m *Monitor) CountOpenAttempt() {
	m.mu.Lock()
	m.openAttempts++
	m.mu.Unlock()
}

// Card assembles the current snapshot.
func (m *Monitor) Card() Card {
	stats := m.pipe.Stats()
	m.mu.Lock()
	probe := m.lastProbe
	radio, present, attempts, absence := m.radio, m.devicePresent, m.openAttempts, m.absence
	instance, listen := m.instance, m.listen
	var suspendedMs *uint64
	if m.suspendWatched {
		ms := uint64(m.suspendTotal.Milliseconds())
		suspendedMs = &ms
	}
	suspendedAt := m.suspendAt
	m.mu.Unlock()

	var frames *FrameCounts
	if m.census.Enabled() {
		counts := m.census.Counts()
		frames = &counts
	}

	return Card{
		Version:            build.Version + " " + build.Platform(),
		StartedAt:          m.started,
		Now:                time.Now(),
		RadioType:          string(radio),
		Instance:           instance,
		Listen:             listen,
		BytesToClient:      stats.BytesToClient,
		BytesFromClient:    stats.BytesFromClient,
		Client:             stats.Client,
		Connects:           stats.Connects,
		Takeovers:          stats.Takeovers,
		RecentTakeovers:    stats.RecentTakeovers,
		Contenders:         stats.Contenders,
		Refused:            stats.Refused,
		RefusedHosts:       stats.RefusedHosts,
		Disconnects:        stats.Disconnects,
		LastEvent:          stats.LastEvent,
		LastEventAt:        stats.LastEventAt,
		LastDeviceByteAt:   stats.LastDeviceByteAt,
		LastClientByteAt:   stats.LastClientByteAt,
		DeviceErrors:       stats.DeviceErrors,
		DevicePresent:      present,
		OpenAttempts:       attempts,
		DeviceAbsentReason: absence,
		Probe:              probe,
		Frames:             frames,
		SuspendedMs:        suspendedMs,
		SuspendedAt:        suspendedAt,
	}
}

// Run probes on one timer and logs the whole card on a slower one, until ctx ends.
func (m *Monitor) Run(ctx context.Context, probeEvery, reportEvery time.Duration) {
	probes := time.NewTicker(probeEvery)
	defer probes.Stop()
	reports := time.NewTicker(reportEvery)
	defer reports.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-probes.C:
			// Every family, before the probe's own filter: suspend is a USB matter, not a
			// protocol one.
			m.checkSuspend()
			// Asked each tick rather than once at startup: which radio this is gets learned
			// when one is found, not when tether starts, and it can change under us if
			// somebody swaps the dongle for a different family.
			m.mu.Lock()
			probeable := m.radio == family.ZNP
			m.mu.Unlock()
			if !probeable {
				continue
			}
			result, err := m.Probe()
			switch {
			case errors.Is(err, pipe.ErrBusy):
				// A client is on the device, so the radio is already being proved alive by
				// something with a better claim to it. Silent on purpose: one line a minute
				// saying "did not need to check" is noise in the log that matters.
			case err != nil:
				log.Printf("management: the radio did not answer: %v", err)
			default:
				log.Printf("management: the radio answered in %v (capabilities 0x%04x)",
					result.RTT.Round(time.Microsecond), result.Capabilities)
			}
		case <-reports.C:
			log.Printf("management: %s", m.Card().Summary())
		}
	}
}

// Summary is the card on one line, for the log. Dense and greppable on purpose: this is what
// somebody scrolls back through at the point where they have stopped trusting anything.
func (c Card) Summary() string {
	s := fmt.Sprintf("up %v, %s, %d B to client / %d B from client, "+
		"%d connects / %d takeovers / %d disconnects, %d device errors",
		c.Now.Sub(c.StartedAt).Round(time.Second), c.RadioType,
		c.BytesToClient, c.BytesFromClient,
		c.Connects, c.Takeovers, c.Disconnects, c.DeviceErrors)
	if c.Client != "" {
		s += ", client " + c.Client
	} else {
		s += ", no client"
	}
	// Only when the device is missing, and in shouting case, for the same reason the resets
	// below are: this is a line somebody greps for, and a permanent ", device present" would
	// make the search useless.
	if !c.DevicePresent {
		s += fmt.Sprintf(", NO DEVICE after %d open attempts", c.OpenAttempts)
		if c.DeviceAbsentReason != "" {
			s += " — " + c.DeviceAbsentReason
		}
	}
	// Only when nonzero, and shouting, for the same reason as NO DEVICE above.
	if c.SuspendedMs != nil && *c.SuspendedMs > 0 {
		s += fmt.Sprintf(", USB SUSPENDED %v WHILE HELD (last %v ago)",
			time.Duration(*c.SuspendedMs)*time.Millisecond, c.Now.Sub(c.SuspendedAt).Round(time.Second))
	}
	if !c.LastDeviceByteAt.IsZero() {
		s += fmt.Sprintf(", radio last spoke %v ago", c.Now.Sub(c.LastDeviceByteAt).Round(time.Second))
	}
	switch {
	case c.Probe == nil:
		s += ", radio not probed"
	case c.Probe.OK:
		s += fmt.Sprintf(", radio answered %v ago in %.2fms",
			c.Now.Sub(c.Probe.At).Round(time.Second), c.Probe.RTTms)
	default:
		s += fmt.Sprintf(", radio silent as of %v ago (%s)",
			c.Now.Sub(c.Probe.At).Round(time.Second), c.Probe.Error)
	}
	if f := c.Frames; f != nil {
		s += fmt.Sprintf(", %d radio frames / %d client requests", f.RadioFrames, f.ClientSREQ)
		// Only when nonzero: these are the lines somebody greps for, and a permanent ", 0
		// resets" would make them worthless as a search.
		if resets := f.ResetsPowerUp + f.ResetsExternal + f.ResetsWatchdog; resets > 0 {
			s += fmt.Sprintf(", %d RADIO RESETS (last %s)", resets, f.LastResetReason)
		}
		if f.Rejections > 0 {
			s += fmt.Sprintf(", %d REJECTED FRAMES (last %s)", f.Rejections, f.LastRejectionCode)
		}
		if f.UnframedBytes > 0 {
			s += fmt.Sprintf(", %d unframed bytes", f.UnframedBytes)
		}
	}
	if c.LastEvent != "" {
		s += fmt.Sprintf("; last: %s (%v ago)", c.LastEvent, c.Now.Sub(c.LastEventAt).Round(time.Second))
	}
	return s
}

// ServeStatus answers `tether status` on a unix socket until ctx ends, and takes the restart
// verb on the same socket. Every connection is handed the card first; a reader that wants
// nothing more closes, and one that wants a restart writes `restart-adapter` on a line of its own and
// reads one RestartResult back. That is the whole protocol, and a plain status reader never
// sees any of it.
//
// A failure to listen is returned rather than fatal, and the caller must treat it that way:
// losing the status socket costs observability, and taking the radio down to punish that would
// be the cure being worse than the disease.
func (m *Monitor) ServeStatus(ctx context.Context, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("making the directory for the status socket: %w", err)
	}
	// A socket left behind by a process that was killed would otherwise make this fail
	// forever. Removing it is safe because the path carries our process id and no live process
	// shares it, so whatever is here was left by a dead tether. With one shared path it would
	// not be safe: a second tether would remove the first's socket, and the first would go on
	// listening on an inode nothing could reach.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clearing a stale status socket: %w", err)
	}

	listener, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("listening on the status socket %s: %w", path, err)
	}
	defer listener.Close()
	// Connectable by the user tether runs as, and by root — nobody else. The socket resets the
	// radio on request, so who can connect is who can take a Zigbee network down for a few
	// seconds. net.Listen leaves the file at 0777 &^ umask, which is the service manager's
	// choice rather than ours and can leave the group able to connect, so the mode is set
	// after the bind. A failure to set it is fatal to the socket rather than logged past: a
	// socket that resets a radio is not served at a mode nobody chose.
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("restricting the status socket to its owner: %w", err)
	}
	log.Printf("management: status readable at %s", path)

	go func() {
		<-ctx.Done()
		listener.Close()
	}()

	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accepting on the status socket: %w", err)
		}
		go m.answer(conn)
	}
}

// commandWait is how long a connection may take to say what it wants after the card. A status
// reader closes at once; this bounds one that does neither.
const commandWait = 5 * time.Second

func (m *Monitor) answer(conn net.Conn) {
	defer conn.Close()
	// A reader that has gone away must not hold a goroutine open against a pipe that is busy
	// serving a radio.
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := json.NewEncoder(conn).Encode(m.Card()); err != nil {
		log.Printf("management: could not answer a status request: %v", err)
		return
	}

	_ = conn.SetReadDeadline(time.Now().Add(commandWait))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return // the status reader closing, which is the common case
	}
	var result RestartResult
	switch command := strings.TrimSpace(line); command {
	case "restart-adapter":
		result = m.Restart()
	default:
		result = failed(fmt.Sprintf("%q is not something tether does; the one command is restart-adapter", command))
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := json.NewEncoder(conn).Encode(result); err != nil {
		log.Printf("management: could not answer a restart request: %v", err)
	}
}

// RequestRestart asks a running tether to restart its radio, and returns what that came to.
// The error is for not reaching the tether; a restart it attempted and failed is a result.
func RequestRestart(path string) (RestartResult, error) {
	conn, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return RestartResult{}, fmt.Errorf("no tether answering at %s: %w", path, err)
	}
	defer conn.Close()
	// Long enough for a probe to finish, the restart to wait out its whole deadline, and the
	// ping after it.
	_ = conn.SetDeadline(time.Now().Add(busyRetry + 2*restartTimeout + 5*time.Second))

	dec := json.NewDecoder(conn)
	var card Card
	if err := dec.Decode(&card); err != nil {
		return RestartResult{}, fmt.Errorf("reading the status from %s: %w", path, err)
	}
	if _, err := io.WriteString(conn, "restart-adapter\n"); err != nil {
		return RestartResult{}, fmt.Errorf("asking %s for a restart: %w", path, err)
	}
	var result RestartResult
	if err := dec.Decode(&result); err != nil {
		return RestartResult{}, fmt.Errorf("reading the restart result from %s: %w", path, err)
	}
	return result, nil
}

// ReadStatus fetches and decodes a card from a running tether. It is the client half of the
// status verb, and lives here so that the shape is written down once.
func ReadStatus(path string) (Card, error) {
	conn, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return Card{}, fmt.Errorf("no tether answering at %s: %w", path, err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

	var card Card
	if err := json.NewDecoder(conn).Decode(&card); err != nil {
		return Card{}, fmt.Errorf("reading the status from %s: %w", path, err)
	}
	return card, nil
}

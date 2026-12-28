package mcp

import (
	"container/list"
	"context"
	"fmt"
	"slices"
	"sync"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/internal/jsonschema"
	"go.vel.build/velocity/problem"
)

// The budget of the input schemas one client holds for agents, all its
// tools, turns and credentials together: four schemas at the per-schema
// pattern cap of internal/jsonschema, in its units, and eight at its
// 64 KiB size cap.
const (
	toolsInst  = 200000
	toolsBytes = 8 * 64 << 10
)

// maxSizes is how many estimates a client keeps before it starts to forget
// the older ones: a chosen bound, four lists of the default MaxItems.
const maxSizes = 4000

// maxWhy bounds the kept text of why a schema does not read, which may
// quote the server.
const maxWhy = 256

// whyBudget is why a tool past the client's schema budget is left out.
const whyBudget = "its input schema is past the budget of this server's tool schemas"

// Why a turn cannot hold its tools' schemas: open turns leave no room for
// them, or they are past the budget with no other turn open, such as the
// tools of several lists in one turn.
var (
	errRoom  = problem.New(problem.Unavailable, "open turns hold the room for this server's tool schemas; try again")
	errLarge = problem.New(problem.Unavailable, "the turn's tool schemas are past the budget of this server's; give it fewer tools")
)

// cost is what a schema counts against the budget.
type cost struct{ inst, bytes int }

// plus returns c and d together.
func (c cost) plus(d cost) cost { return cost{c.inst + d.inst, c.bytes + d.bytes} }

// minus returns c without d.
func (c cost) minus(d cost) cost { return cost{c.inst - d.inst, c.bytes - d.bytes} }

// fits reports whether c is within the budget.
func (c cost) fits() bool { return c.inst <= toolsInst && c.bytes <= toolsBytes }

// estimate is what a tool's input schema costs, from its parse alone, or
// why it does not read.
type estimate struct {
	cost
	why string
}

// schemaTable is a client's input schemas by tool digest and era, shared
// by every turn and credential. It is the one place that holds them, and
// their total never passes the budget. An open turn's schemas stay until
// it ends; every other schema is dropped when another needs its room.
// Nothing is read or built while mu is held.
type schemaTable struct {
	mu      sync.Mutex
	entries map[string]*schemaEntry
	// cost is what every entry counts, and open the part of open turns.
	cost
	open cost
	// unused are the built entries of no open turn, the oldest first.
	unused list.List
	// sizes are the estimates made lately, so an unchanged tool past the
	// budget is not cleaned and sized again; past maxSizes they become
	// older, and the older go.
	sizes, older map[string]estimate
}

// schemaEntry is one input schema in the table, counted from before it is
// read until it is dropped, which empties it. A turn adds one it has yet to
// read, so its room is sure.
type schemaEntry struct {
	key  string
	size cost
	// s is nil until it is read.
	s     *jsonschema.Schema
	built jsonschema.Patterns
	// leases are the tools on it, turns the open turns that hold it, and
	// at its place in unused.
	leases, turns int
	at            *list.Element
	// ready is closed once a read under way ends, and nil after.
	ready chan struct{}
	gone  bool
}

// lease is one list's tool on an entry, and its ai.Schema's aihook.Lease.
// The table's mu guards e and turns.
type lease struct {
	// c lists the server's tools again, and name and digest say which one
	// the lease is on.
	c                 *Client
	name, digest, key string
	size              cost
	legacy            bool
	// e is the entry, nil once a turn on the lease ended, and gone when
	// another took its room. turns are the open ones on the lease.
	e     *schemaEntry
	turns int
}

// Schema returns the schema and its built patterns, nil while the table
// does not have it for this lease.
func (l *lease) Schema() (*jsonschema.Schema, jsonschema.Patterns) {
	t := &l.c.sh.schemas
	t.mu.Lock()
	defer t.mu.Unlock()

	if l.e == nil {
		return nil, nil
	}

	return l.e.s, l.e.built
}

// Hold holds the schemas of all, the leases of one turn, until release:
// all of them, or none and why. One that ended an earlier turn, or whose
// room was taken, is read from the server's list again.
func (l *lease) Hold(ctx context.Context, all []aihook.Lease) (release func(), err error) {
	// Hold each client's in one step.
	byClient := map[*clientShared][]*lease{}
	var order []*clientShared
	for i, a := range all {
		m := a.(*lease)
		if slices.Contains(all[:i], a) {
			continue
		}

		if byClient[m.c.sh] == nil {
			order = append(order, m.c.sh)
		}

		byClient[m.c.sh] = append(byClient[m.c.sh], m)
	}

	var held []func()
	release = func() {
		for _, r := range held {
			r()
		}
	}

	for _, sh := range order {
		r, err := sh.schemas.hold(ctx, byClient[sh])
		if err != nil {
			release()

			return nil, err
		}

		held = append(held, r)
	}

	return release, nil
}

// hold holds ls, one turn's leases on this table.
func (t *schemaTable) hold(ctx context.Context, ls []*lease) (release func(), err error) {
	again, err := t.start(ls)
	if err != nil {
		return nil, fmt.Errorf("mcp: %w", err)
	}

	release = func() {
		t.mu.Lock()
		defer t.mu.Unlock()

		for _, l := range ls {
			t.leave(l)
		}
	}

	if err := t.again(ctx, again); err != nil {
		release()

		return nil, err
	}

	return release, nil
}

// start adds an open turn on each of ls, and an entry to read for each the
// table does not have. It is one step: of many turns that start at once
// and do not all fit, some start whole. again are the leases to read from
// the server's list. It holds nothing and fails when they do not fit
// beside the open turns.
func (t *schemaTable) start(ls []*lease) (again []*lease, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	for {
		// Count what the turn adds, each schema once.
		var all, added, missing cost
		mine := map[string]bool{}
		for _, l := range ls {
			if mine[l.key] {
				continue
			}

			mine[l.key] = true
			all = all.plus(l.size)
			e := t.entries[l.key]
			if e == nil {
				missing = missing.plus(l.size)
			}

			if e == nil || e.turns == 0 {
				added = added.plus(l.size)
			}
		}

		switch {
		case !all.fits():
			return nil, errLarge
		case !t.open.plus(added).fits():
			return nil, errRoom
		}

		// Make the room; when that had to wait, look again.
		if t.makeRoom(missing, mine) {
			break
		}
	}

	for _, l := range ls {
		if l.e == nil || l.e.s == nil {
			again = append(again, l)
		}

		e := t.entries[l.key]
		if e == nil {
			e = t.add(l.key, l.size)
		}

		t.join(l, e)
	}

	return again, nil
}

// again confirms ls, which a turn holds, by the server's list, and reads
// those no one has read.
func (t *schemaTable) again(ctx context.Context, ls []*lease) error {
	lists := map[*Client]map[string]ToolInfo{}
	for _, l := range ls {
		// List each credential's tools once; a name listed twice is no
		// tool.
		tools, ok := lists[l.c]
		if !ok {
			listed, err := l.c.Tools(ctx)
			if err != nil {
				return err
			}

			tools = map[string]ToolInfo{}
			for _, ti := range listed {
				if _, twice := tools[ti.Name]; twice {
					ti = ToolInfo{Name: ti.Name}
				}

				tools[ti.Name] = ti
			}

			lists[l.c] = tools
		}

		// The turn gets the definition it had, or none.
		ti, ok := tools[l.name]
		if !ok || ti.Digest() != l.digest || !t.reread(l, ti) {
			return fmt.Errorf("mcp: tool %s: %w", quote(l.name), toolChanged())
		}
	}

	return nil
}

// reread reads the entry of l, which a turn holds, from ti unless it is
// read already. It returns false when ti does not read.
func (t *schemaTable) reread(l *lease, ti ToolInfo) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	e := t.wait(l.key)
	if e.s != nil {
		return true
	}

	return t.fill(e, func() (*jsonschema.Schema, string) { return readSchema(ti, l.legacy) }) == ""
}

// fill reads e by read and builds its patterns, or returns why it cannot.
// mu is held, and let go meanwhile.
func (t *schemaTable) fill(e *schemaEntry, read func() (*jsonschema.Schema, string)) string {
	e.ready = make(chan struct{})
	t.mu.Unlock()
	s, why := read()
	var built jsonschema.Patterns
	if why == "" {
		built, why = build(s)
	}

	t.mu.Lock()
	close(e.ready)
	e.ready = nil
	if why == "" {
		e.s, e.built = s, built
	}

	t.rest(e)

	return why
}

// join adds an open turn on l, and on e, l's entry. mu is held.
func (t *schemaTable) join(l *lease, e *schemaEntry) {
	if l.e == nil || l.e.gone {
		l.e = e
		e.leases++
	}

	l.turns++
	if e.turns++; e.turns == 1 {
		t.open = t.open.plus(e.size)
		t.used(e)
	}
}

// leave ends an open turn on l. The last on l takes l off its entry. mu is
// held.
func (t *schemaTable) leave(l *lease) {
	e := l.e
	if l.turns--; l.turns == 0 {
		l.e = nil
		e.leases--
	}

	if e.turns--; e.turns == 0 {
		t.open = t.open.minus(e.size)
		t.rest(e)
	}
}

// rest puts e, when no turn holds it and it is not being read, with the
// unused, or drops it when it was not read or no tool is on it. mu is held.
func (t *schemaTable) rest(e *schemaEntry) {
	switch {
	case e.turns > 0 || e.ready != nil:
	case e.s == nil || e.leases == 0:
		t.drop(e)
	default:
		e.at = t.unused.PushBack(e)
	}
}

// makeRoom drops unused entries, the oldest first and none of keep, until
// size fits beside the rest. When only schemas being built are in the way
// it waits for one and returns false: the table may have changed. mu is
// held, and let go while it waits.
func (t *schemaTable) makeRoom(size cost, keep map[string]bool) bool {
	for at := t.unused.Front(); at != nil && !t.plus(size).fits(); {
		e := at.Value.(*schemaEntry)
		at = at.Next()
		if !keep[e.key] {
			t.drop(e)
		}
	}

	if t.plus(size).fits() {
		return true
	}

	for _, e := range t.entries {
		if e.ready != nil && e.turns == 0 {
			t.wait(e.key)

			break
		}
	}

	return false
}

// wait returns key's entry once no one is reading it, or nil when the table
// has none. mu is held, and let go while it waits.
func (t *schemaTable) wait(key string) *schemaEntry {
	e := t.entries[key]
	for e != nil && e.ready != nil {
		ready := e.ready
		t.mu.Unlock()
		<-ready
		t.mu.Lock()
		e = t.entries[key]
	}

	return e
}

// add puts an entry yet to be read in the table. mu is held.
func (t *schemaTable) add(key string, size cost) *schemaEntry {
	if t.entries == nil {
		t.entries = map[string]*schemaEntry{}
	}

	e := &schemaEntry{key: key, size: size}
	t.entries[key] = e
	t.cost = t.plus(size)

	return e
}

// used takes e off the unused entries. mu is held.
func (t *schemaTable) used(e *schemaEntry) {
	if e.at != nil {
		t.unused.Remove(e.at)
		e.at = nil
	}
}

// drop takes e out of the table and empties it, so no tool on it keeps the
// schema. mu is held.
func (t *schemaTable) drop(e *schemaEntry) {
	t.used(e)
	delete(t.entries, e.key)
	t.cost = t.minus(e.size)
	e.s, e.built, e.gone = nil, nil, true
}

// schemaCall reads the input schemas of one AgentTools call.
type schemaCall struct {
	t      *schemaTable
	legacy bool
	// offered are the schemas the call offers, by key: together with the
	// open turns' they must fit, whatever other lists hold.
	offered map[string]cost
	keep    map[string]bool
	total   cost
}

// call starts reading the schemas of one AgentTools call.
func (t *schemaTable) call(legacy bool) *schemaCall {
	return &schemaCall{t: t, legacy: legacy, offered: map[string]cost{}, keep: map[string]bool{}}
}

// end forgets the older estimates once there are many: between calls, so
// one long list is never forgotten while it is read.
func (c *schemaCall) end() {
	c.t.mu.Lock()
	defer c.t.mu.Unlock()

	if len(c.t.sizes) > maxSizes {
		c.t.sizes, c.t.older = nil, c.t.sizes
	}
}

// fits reports whether the call may offer key's schema of size too. t.mu
// is held.
func (c *schemaCall) fits(key string, size cost) bool {
	// Most often all fit, even with those of an open turn counted twice.
	if c.t.open.plus(c.total).plus(size).fits() {
		return true
	}

	// Count each once.
	sum := c.t.open
	add := func(key string, size cost) {
		if e := c.t.entries[key]; e == nil || e.turns == 0 {
			sum = sum.plus(size)
		}
	}

	add(key, size)
	for k, s := range c.offered {
		add(k, s)
	}

	return sum.fits()
}

// offer returns the lease of tool ti of client cl on e. t.mu is held.
func (c *schemaCall) offer(cl *Client, ti ToolInfo, digest string, e *schemaEntry) *lease {
	c.offered[e.key], c.keep[e.key] = e.size, true
	c.total = c.total.plus(e.size)
	e.leases++

	// The newest list's go last.
	if e.at != nil {
		c.t.unused.MoveToBack(e.at)
	}

	return &lease{c: cl, name: ti.Name, digest: digest, key: e.key, size: e.size, legacy: c.legacy, e: e}
}

// read returns the input schema of tool ti of client cl, whose Digest is
// digest, or why it is left out: it does not clean or read, or it is past
// the budget. It is built only once its estimate fits.
func (c *schemaCall) read(cl *Client, ti ToolInfo, digest string) (ai.Schema, string) {
	l, why := c.lease(cl, ti, digest)
	if why != "" {
		return ai.Schema{}, why
	}

	return aihook.LeasedSchema(l).(ai.Schema), ""
}

// lease is read's lease.
func (c *schemaCall) lease(cl *Client, ti ToolInfo, digest string) (*lease, string) {
	key := fmt.Sprintf("%s\x00%t", digest, c.legacy)
	t := c.t
	t.mu.Lock()
	defer t.mu.Unlock()

	// Refuse it by its last estimate, or take it from the table.
	size, sized := t.size(key)
	switch {
	case size.why != "":
		return nil, size.why
	case sized && !c.fits(key, size.cost):
		return nil, whyBudget
	}

	if e := t.wait(key); e != nil && e.s != nil && c.fits(key, e.size) {
		return c.offer(cl, ti, digest, e), ""
	}

	// Clean it and size it from its parse.
	t.mu.Unlock()
	s, why := readSchema(ti, c.legacy)
	t.mu.Lock()
	if why != "" {
		return nil, t.refuse(key, why)
	}

	inst, bytes := s.Cost()
	size = estimate{cost: cost{inst, bytes}}
	t.keep(key, size)

	// Make room for it, unless another call or turn brought it meanwhile.
	e := t.wait(key)
	for e == nil && c.fits(key, size.cost) && !t.makeRoom(size.cost, c.keep) {
		e = t.wait(key)
	}

	if !c.fits(key, size.cost) {
		return nil, whyBudget
	}

	if e == nil {
		e = t.add(key, size.cost)
	}

	// The lease is on it first, so it stays once it is read.
	l := c.offer(cl, ti, digest, e)
	if e.s != nil {
		return l, ""
	}

	if why := t.fill(e, func() (*jsonschema.Schema, string) { return s, "" }); why != "" {
		return nil, t.refuse(key, why)
	}

	return l, ""
}

// readSchema cleans and reads ti's input schema, or says why it cannot.
func readSchema(ti ToolInfo, legacy bool) (*jsonschema.Schema, string) {
	raw, err := cleanSchema(ti.Input, legacy)
	if err != nil {
		return nil, "its input schema " + err.Error()
	}

	s, err := jsonschema.Read(raw)
	if err != nil {
		return nil, whyRead + err.Error()
	}

	return s, ""
}

// build builds the patterns of s, or says why it cannot.
func build(s *jsonschema.Schema) (jsonschema.Patterns, string) {
	built, err := s.Build()
	if err != nil {
		return nil, whyRead + err.Error()
	}

	return built, ""
}

// whyRead leads why a schema does not read or build.
const whyRead = "its input schema does not read: "

// size returns key's kept estimate, and false when there is none. mu is
// held.
func (t *schemaTable) size(key string) (estimate, bool) {
	if size, ok := t.sizes[key]; ok {
		return size, true
	}

	// One still used is kept with the newer.
	size, ok := t.older[key]
	if ok {
		t.keep(key, size)
	}

	return size, ok
}

// keep keeps key's estimate. mu is held.
func (t *schemaTable) keep(key string, size estimate) {
	if t.sizes == nil {
		t.sizes = map[string]estimate{}
	}

	t.sizes[key] = size
}

// refuse keeps why key's schema does not read, and returns it. mu is held.
func (t *schemaTable) refuse(key, why string) string {
	why = cutText(why, maxWhy)
	t.keep(key, estimate{why: why})

	return why
}

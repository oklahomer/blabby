# ADR-008: No Redis — why grain memory hydrated from the store replaces a cache tier

- **Status:** Accepted
- **Date:** 2026-12-30
- **Related:** [ADR-007](adr-007-database-authoritative-persistence.md), [ADR-010](adr-010-eventual-consistency-model.md), [ADR-005](adr-005-unconditional-fan-out.md), [ADR-002](adr-002-client-protocol.md), [ADR-006](adr-006-bidirectional-watch-pattern.md)

## Context

A conventional chat backend reaches for a cache early: hot room state, recent
messages, presence — all the data whose read rate dwarfs its write rate ends up in
Redis, in front of the database, with the application managing the cache's lifecycle
(population, invalidation, TTLs) and its failure modes (dual writes, stale reads,
cold starts).

The actor model changes the premise that makes a cache tier necessary. A virtual
actor *is* a memory-resident, single-writer representation of one entity's hot
state, activated on demand and addressable from anywhere in the cluster
([ADR-001](adr-001-grain-topology.md)). A Room grain holds its member set and the
room's most recent timeline events in memory (`internal/grain/room/state.go`); a User
grain holds its connection set and joined rooms (`internal/grain/user/state.go`).
Reads served by a grain are answered from process memory, serialized with the writes
that produce them.

PostgreSQL is now the source of truth for the durable domain
([ADR-007](adr-007-database-authoritative-persistence.md)): a grain hydrates its hot
state from the store when it activates. The question this ADR settles is whether a
cache tier appears **between** the grains and that database — the reflex a
store-of-record usually triggers.

## Decision

**No. A grain's in-memory state is a working copy hydrated from the authoritative
store, and it is also the read path for hot state — there is no separate cache tier,
in any phase. Reads that need hot state ask the grain; reads that need the room
catalogue or a page of history query PostgreSQL directly. No Redis.**

- **Hot state is served by the owning grain from memory.** Membership, recent
  events, and connection sets are answered by the grain. Membership is hydrated from
  the store on activation, and recent events when they are first requested
  ([ADR-007](adr-007-database-authoritative-persistence.md)).
  The grain's copy is not a second *independent* writer racing the database — it is
  rebuilt from the record of truth and reflects the grain's own serialized writes.
- **The Room grain supplies a room's recent events when a client connects or
  joins.** The grain loads the newest 30 timeline events, messages and membership
  changes alike, at the first request for them. Each event it commits afterwards enters
  the window and evicts the oldest one. After a failed write, whose event may be
  durable all the same, the grain drops the window, and the next request loads it
  again. Commands do not need the window, so a timeline that cannot be read leaves the
  room usable. A connecting client receives the window of every
  joined room over the WebSocket. After a join, every connection of the user receives
  the `joined` event and then the window of that room the same way
  ([ADR-002](adr-002-client-protocol.md)). An empty window is sent as an empty list,
  so a client can tell a room without events from a window that did not arrive.
- **Cold reads go straight to PostgreSQL.** The gateway reads the room catalogue and
  every page of `GET /rooms/{id}/events` from the database, the newest page included.
  A client that wants more than the recent events continues from the cursor it
  received with them. A history read also checks the caller's membership there.
  The membership row is the record of truth, and the check activates no grain for a
  request that otherwise needs only the database.
  Accepting the database's latency for cold queries is the trade; cold queries are
  rare and bounded in a chat workload.
- **Presence-like facts stay with their owning actors.**
  [ADR-005](adr-005-unconditional-fan-out.md) shows the delivery design that avoids
  needing a shared presence store at all.

## Consequences

### Positive

- **The dual-write problem never exists.** Hot state has one live writer — the
  grain, rebuilding from the store and serializing its own updates — so there is no
  invalidation protocol, no stale-cache window, no cache-aside discipline to enforce
  across every write site.
- **One less infrastructure dependency** to deploy, secure, monitor, and explain —
  significant for a reference codebase where every component must earn its place in
  the reader's mental model.
- **Consistency semantics stay uniform.** Reads from grains carry the single-writer
  guarantees of [ADR-010](adr-010-eventual-consistency-model.md); a cache tier would
  add a second, subtly different consistency regime (TTL-bounded staleness) that
  every consumer would have to reason about separately.
- **The hot path is already measured by the actor runtime.** Grain mailbox depth
  and call latency are the observability surface; no separate cache-hit-rate
  dimension required.

### Negative

- **Cold history reads pay full database latency** with no warm layer to absorb
  repeated requests. If a usage pattern emerges where many clients page the same
  history range, the database bears it; the mitigations (indexed reads per
  [ADR-007](adr-007-database-authoritative-persistence.md), PostgreSQL's own buffer
  cache) are real but bounded.
- **Grain memory is per-activation, not shared.** Two grains needing the same
  derived data each hold their own copy (the Room grain's denormalized member refs
  are exactly this). Accepted as the cost of ownership clarity.
- **Scale ceiling moves to grain placement.** A truly hot entity (one room with
  enormous fan-in) concentrates load on one activation rather than being smeared
  across cache replicas. The actor-model answer (sharding the entity itself) is a
  redesign of that entity, not a cache.
- **Every connect activates the Room grain of every joined room.** Recent events
  exist only in an active grain, so a user in many idle rooms causes one activation,
  with its database reads, per room. An idle connection repeats this whenever its User
  grain passivates and the connection registers again
  ([ADR-006](adr-006-bidirectional-watch-pattern.md)). That interval is shorter than
  the Room grain's passivation timeout, so a room stays active while any member has an
  idle connection. A member who keeps sending commands or receiving events keeps the
  User grain active, so nothing is repeated, and a quiet room passivates.
- **A room's deliveries wait while a joining user's recent events are fetched.** The
  User grain fetches them while it handles the notification of the join, so that each
  connection receives them ahead of the messages that follow. The Room grain's fan-out
  worker waits for that call, and so does every other room's worker that reaches the
  joining user meanwhile. The `joined` event for the other members, later messages, and
  the joining user's other commands are normally delayed by one read from memory, or
  by one database read if the window is not loaded yet. If the Room grain does not
  answer, the fetch gives up after about two seconds, or later if the grain must be
  located first. When several users join a slow room at once, their delays add up.
- **The device that joins usually reads the history once.** The HTTP response does not
  wait for the recent events, so the client opens the room before they arrive.
- **A lost `joined` notification also loses the recent events.** The device that joined
  reads the history instead. The user's other devices do not list the room until they
  load the list again.
- **A retried join can deliver the recent events twice.** This happens if the first
  response was lost. Clients dedup events by ID.
- **A delivery missed during a session stays missing until the next recent events
  arrive.** A client does not read history for a room whose recent events it holds.
  A reconnect, or the re-registration in [ADR-006](adr-006-bidirectional-watch-pattern.md),
  sends them again. If that repeat fails for a room, the client gets no sign of it.
- **Two activations of one Room grain can each miss the other's events.** The cluster
  can briefly host both during a network partition. Each window then holds only the
  writes of its own activation, so recent events can have gaps that the history read
  does not have.

### Neutral

- PostgreSQL's internal caching still exists and serves repeated cold reads; "no
  Redis" removes the *application-managed* cache tier, not the database's own memory.

## Alternatives considered

### Redis cache-aside in front of PostgreSQL

The conventional tier: read through the cache, invalidate on write. Rejected: it
duplicates state the grain already holds in memory, and re-imports the exact
problems the actor model dissolves — invalidation correctness, write-ordering
between store and cache, and cold-start stampedes. The cache would be a second copy
of a copy.

### Redis as shared presence / fan-out bus

Use Redis pub/sub to broadcast events and a presence hash to filter delivery.
Rejected: replaces cluster messaging the framework already provides, and
reintroduces the shared-presence-store design that
[ADR-005](adr-005-unconditional-fan-out.md) rejects — a second source of
connectivity truth that can disagree with the User grain's death-watch-maintained
set.

### Per-gateway in-process caches

Cache hot reads in each gateway process. Rejected: N gateways means N
independently-stale copies with no invalidation channel, for reads the owning grain
can already serve cluster-wide at memory speed.

## References

- [ADR-007](adr-007-database-authoritative-persistence.md) — the authoritative store
  this decision declines to put a cache in front of, and the activation-time
  hydration that fills grain memory.
- [ADR-010](adr-010-eventual-consistency-model.md) — the consistency regime
  grain-served reads inherit.
- [ADR-005](adr-005-unconditional-fan-out.md) — the delivery design that removes the
  presence-store temptation.
- `internal/grain/room/state.go` — the in-memory member cache and recent-event
  window that *are* the hot tier.

# 0081: Usage a model's price cannot price is never free

Status: accepted
Date: 2026-12-04

Replaces [ADR 0078](README.md#removed). Extends
[ADR 0028](0028-streamed-model-responses-and-estimated-interrupts.md#decision).

## Problem and constraints

An administrator's pricing file gives each model a rate per token category:
input, cached input, output, and the optional five-minute and one-hour cache
writes. A loaded file must state positive input, cached-input and output
rates; the cache-write rates may be omitted.

The gateway held these rates as plain `int64` fields, so an omitted rate read
as 0, and every caller had to remember to check. Callers forgot, the same way,
in turn:

- The interrupt estimate priced a missing cache-write rate at the input rate
  (fixed in 4fb32a4c), then a missing rate of any category at 0 (fixed in
  343b2c79, recorded in ADR 0078). Each fix patched that one caller.
- The [budget cut](../guides/model-provider-auth.md#budget-cut) still priced
  observed usage that way. Cache-write tokens without a rate counted as free,
  so an unbounded call under a cost cap was cut late, or not at all, while
  the provider billed the writes past the cap.
- Reservation planning priced a request's bytes at the highest of the input
  and cache-write rates and its output bound at the output rate, multiplying
  in 0 for a missing input or output rate. The bounded reservation then
  understated what the call could cost.
- The observed-usage price read a cost too large to hold as 0.

Settlement had it right: `costAnthropic` refuses a non-zero count in a
category with no rate, and a completed call with such usage is charged its
whole reservation.

Constraints:

- The pricing file's JSON format must not change.
- The gateway must not charge or count usage at less than settlement would,
  wherever it prices usage: the workload chooses when to interrupt, and the
  provider bills while a stream runs.
- A rule that each caller must remember has already failed twice, so the fix
  has to stop the next caller too.

## Decision

**Rates are read only through a type that says whether a rate is stated.** A
model's price is `price.Price` in `internal/endpoints/model/price`. Its rates
are unexported, so code outside that package can't read one. Callers get a
rate from `Rate(category)`, which returns the rate and whether the price
states it, or price tokens with `Cost(tokens...)`, which fails with
`ErrUnpriced` for a non-zero count in a category with no rate. A count of 0
needs no rate. `price.Rates` is the pricing file's JSON shape, with the same
field names, and only `price.New` turns it into a `Price`. A caller that reads
a raw rate field doesn't compile.

**Under a cost cap, usage that can't be priced is charged the whole
reservation, wherever the gateway prices it.** Usage can't be priced when it
has a non-zero count, reported by the provider or estimated by the gateway, in
a category with no rate, or when its cost overflows. Every path uses `Cost`, so
they agree:

- **Settlement.** A completed call is charged its whole reservation, as
  before.
- **Interrupt.** An interrupted call is charged its whole reservation when its
  reported usage can't be priced, as ADR 0078 decided. This now also covers
  the estimate's own counts: output estimated from visible bytes or elapsed
  time, in a category with no output rate, is unpriced, not free.
- **Budget cut.** An unbounded call whose observed usage can't be priced is
  cut at once, as if it had reached its reservation: the workload gets the
  protocol's budget error event, the provider call is cancelled and the whole
  reservation is charged. The audit `endReason` is `budget_cut`, and the log
  `Charged model reservation in full` carries the detail `administrator
  pricing is unavailable` instead of `observed usage reached the reservation`.
- **Reservation planning.** A request whose bounded reservation can't be
  priced is unbounded and reserves all remaining capacity. A cache-write rate
  the price doesn't state is left out when choosing the highest input-side
  rate, as before. A cache write in that category is unpriced at settlement.
- **Recovery charge.** A call whose recovery estimate can't be priced is
  charged its whole reservation in cost.

OpenAI admission checks its three required rates through `Rate`.

## Alternatives

- **Unexported fields in the `model` package.** Smaller, but the call,
  handler and drain code are in the same package and could still read them.
  It moves the rule without enforcing it.
- **A lint rule against raw field reads outside `pricing.go`.** This repository
  has its own analyzers (`sproozilint`), so it would work. It was rejected
  because the compiler is a stronger guard, needs no exception list, and
  catches the mistake in tests and editors with no extra step.
- **Pointer rates (`*int64`).** An omitted rate becomes nil, not 0, but a
  caller can still dereference it unchecked. The mistake becomes a panic
  instead of a quiet undercount.
- **Let an unpriced unbounded call run to settlement.** Settlement charges it
  the whole reservation anyway, so the budget is charged the same. It was
  rejected because the provider keeps billing while the stream runs, and the
  real spend can pass the cap. The cut stops the provider at the first usage
  the gateway can't price.
- **Price a missing cache-write rate at a published multiple of the input
  rate.** This is a guess at a price the administrator didn't set, as ADR
  0078 found when it rejected the input-rate fallback.
- **Require the cache-write rates at admission.** Rejected in ADR 0078 for
  reasons that still hold: the request doesn't say whether the provider will
  write a cache, so admission would refuse every call to the model or none.

## Tradeoffs and consequences

- The cut is mainly a backstop for Anthropic. Under a cost cap, Anthropic
  admission refuses provider-run tools and every request carries
  `max_tokens`, so an Anthropic call is unbounded only when its reservation
  can't be priced: an output bound so large its cost overflows, or a price
  without an input or output rate, which a loaded pricing file can't have.
  Such a call that writes a cache without a rate is cut at `message_start`,
  before any output. On a bounded call, unpriced cache writes are still
  charged the reservation at settlement, and a bounded reservation priced
  without the cache-write rate can be below the provider's bill for them.
  Carry both cache-write rates for a model used with prompt caching.
- A price built in code without an input or output rate makes every
  cost-capped call to the model unbounded, cut at its first reported usage.
  Six record rows for those prices became four, and one more charges its
  estimate's real input cost (160 micro-dollars) instead of the understated
  bounded reservation (135).
- The cut's event to the workload says the call reached its reservation; only
  the log detail says the usage couldn't be priced.
- Every reader of a rate needs one more call, and tests build prices with
  `price.New`.

## Revisit when

- The pricing file's loader accepts models with fewer required rates, or the
  gateway reads rates from a provider rather than a file.
- Telemetry shows calls cut or charged in full for unpriced usage are common.
  Then admission should require the rates, or the rule should change.
- A provider reports a token category the price has no field for. It needs a
  new `price.Category` and the same rule.

## Links

- Implementation: `internal/endpoints/model/price/price.go` (`Price`, `Rate`,
  `Cost`), `internal/endpoints/model/pricing.go` (`LoadPricingTable`,
  `costAnthropic`), `internal/endpoints/model/call.go` (`planReservation`,
  `usage`, `overReservation`, `settleInterrupted`, `reportedUsageUnpriced`),
  `internal/endpoints/model/drain.go` (`recovery`).
- Tests: `internal/endpoints/model/price/price_test.go`,
  `TestUnpricedUsageCutsAnUnboundedCall` in
  `internal/endpoints/model/stream_test.go`, and the rows "under a cost cap" in
  `internal/endpoints/model/testdata/outcomes.txt`.
- References: [Model provider authentication](../guides/model-provider-auth.md#interrupted-calls),
  [Required secrets and config](../reference/required-secrets-and-config.md#model-pricing-format),
  [Harnesses](../reference/harnesses.md) and
  [Security hardening](../reference/security-hardening.md).
- Related: [ADR 0028](0028-streamed-model-responses-and-estimated-interrupts.md)
  (the estimate, the budget cut and the whole-reservation charge).

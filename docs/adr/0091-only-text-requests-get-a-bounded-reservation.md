# 0091: Only text requests get a bounded reservation

Status: accepted
Date: 2026-12-05

Replaces part of
[ADR 0028](0028-streamed-model-responses-and-estimated-interrupts.md#decision):
which requests get a bounded reservation, what it holds, and how an
interrupted request that enables a provider-run tool is charged.

> Amended by [stored threads and several passes](#amendment-stored-threads-and-several-passes):
> a continued Anthropic message thread references input the gateway can't
> size, and a bounded reservation holds only the first of the passes a call
> is charged for.

## Problem and constraints

ADR 0028 gave a self-contained request with an output bound a bounded
reservation of its bytes plus the bound, on the premise that "a token is at
least one byte, so request bytes bound input usage". Bounded calls from one
run run in parallel while their reservations fit, and they are never cut.

The premise holds for text and not for much else a request can carry. The
providers' own documentation bills, among others:

- an Anthropic image at `⌈width/28⌉ × ⌈height/28⌉` tokens, up to 4,784 on
  Claude 4.7 and later, whatever its encoded size
  ([vision](https://platform.claude.com/docs/en/build-with-claude/vision)); a
  1-bit 1092×1092 PNG is 248 bytes for about 1,590 tokens;
- a PDF page as extracted text plus a page image of up to 1,568 tokens
  ([PDF support](https://platform.claude.com/docs/en/build-with-claude/pdf-support));
- an OpenAI image at a model's base tokens even at low detail, 2,833 for
  gpt-4o-mini, so a 90-byte image can cost about 30 times its bytes
  ([images and vision](https://developers.openai.com/api/docs/guides/images-vision));
- an Anthropic-defined tool's hidden prompt, 325 tokens for bash, 974 for the
  text editor and about 4,500 for a 36-byte computer-use toolset entry, and
  for any tools a system prompt of 286 to 804 tokens
  ([tool use pricing](https://platform.claude.com/docs/en/agents-and-tools/tool-use/overview#pricing));
- a Responses reasoning item, whose encrypted content or stored id the
  provider expands by its own rules.

Earlier-turn Anthropic thinking is different. The
[extended thinking](https://platform.claude.com/docs/en/build-with-claude/thinking)
documentation (read 2026-12-05) says the "full thinking content is encrypted
and returned in the `signature` field on each thinking block", that the server
"decrypts the `signature` to reconstruct the original thinking for prompt
construction", and that replayed thinking blocks are "billed as input tokens
like the rest of the conversation history" on models that keep earlier turns
(on models that keep only the last turn they are stripped and not billed). So
the reasoning the provider bills for travels in the bytes the client sends.

A review showed the consequence: five parallel bounded calls, each carrying
20 such images, were admitted within a cap; the provider billed 3.8 times the
cap, and the ledger recorded the cap. Settlement records usage above a
reservation only up to the budget, as ADR 0028 decided and the references
document, so the excess is invisible in the ledger.

The gateway also has to keep ordinary harness traffic parallel: every Claude
Code and Copilot request carries tool definitions and tool results.

A related gap: a request that enables a provider-run tool, such as web search,
is unbounded but its input counted as sizable, so an interrupted call was
charged a bytes estimate while the provider billed the fetched content.

## Decision

1. **A closed schema of text per operation.** `operations` in
   `internal/endpoints/model/sizing.go` lists, for Anthropic Messages,
   Responses and chat completions, the fields that bound output, the
   top-level fields that hold content, the content kinds that are text and
   the tool types whose definitions are text. A request is bounded only when
   every content block, input item and tool entry is a listed kind. Anything
   else makes the call unbounded but sizable: it reserves all remaining
   capacity, runs alone and can meet a budget cut, and an interrupt is still
   estimated from its bytes. That includes inline images, documents, audio
   and file data, Responses `reasoning` items, Anthropic-defined tools and any
   kind the list doesn't name. Anthropic `thinking` and `redacted_thinking`
   blocks are listed as text, and the whole serialized block counts toward
   the bytes: the `thinking` text and `signature`, or a redacted block's
   `data`. That rests on an assumption the documentation doesn't state: that
   the encrypted content is at least one byte per billed token. It would not
   hold if the provider compressed the reasoning before encrypting it, and
   the documentation doesn't say how many input tokens a replayed block is
   billed for. Copilot and the ChatGPT backend reach these handlers on the
   same inspected paths and get the same schema.
2. **One tool-prompt allowance.** A bounded request that carries tools
   reserves 1,000 tokens more, in units and at the highest input rate in cost,
   for the hidden prompt a provider adds when tools are present: Anthropic's
   published maximum of 804 with headroom. OpenAI publishes no figure, and its
   function definitions are billed as input; the same allowance covers their
   formatting.
3. **No per-shape bounds.** The gateway doesn't estimate an image, a page or a
   reasoning item. Those requests run alone instead.
4. **Provider-run tools are charged their reservation on interrupt.** A request
   that enables one is unbounded as before, and an interrupted call, or one
   whose gateway stops, is now charged its whole reservation (`detail`
   `request enables a tool the provider runs itself`), as a request that
   references input the gateway can't size is. Unlike that request, it can
   still meet a budget cut: what the gateway observes is a lower bound on its
   usage, so a cut that fires is never early.

What a cap promises is unchanged: a budget bounds what the ledger admits and
records, not what the provider bills. What the provider bills can now pass the
budget by one unbounded call's context and output, since that call runs alone
with all that remained, or by the tool-prompt allowance's error in each
parallel bounded call.

## Alternatives

- **Settle every call to the provider's usage with no cap at the budget.** The
  ledger would show the excess, but nothing would limit it: parallel bounded
  calls would still overshoot together. It would also change ADR 0028's
  settlement formula and the sealed accounts' finalized usage. Rejected.
- **A per-shape bound, such as a fixed charge per image or page.** It keeps
  image-bearing calls parallel, but it rots silently: Anthropic's per-image
  maximum tripled between model generations, OpenAI's multipliers differ by
  model, and a PDF's page count needs parsing. A stale bound under-reserves
  with no signal. Rejected.
- **Make every request outside the schema unsizable.** An unsizable call is
  never cut and an interrupted one is charged its whole reservation, which is
  everything that remained. Since harnesses resend history, one image would
  make every later Esc in that conversation cost the rest of the budget.
  Rejected; only provider-run tools, whose input really can't be estimated,
  get the reservation charge.
- **Leave replayed Anthropic thinking unbounded.** It needs no assumption
  about the signature's size, but Claude Code with extended thinking replays
  thinking blocks within every tool loop, so its ordinary calls would run one
  at a time. Rejected: the content is inline, not a reference, and the
  assumption has a revisit condition.
- **A deny-list of shapes that aren't text, as before.** It is how the gap
  arose: each new provider kind is bounded until someone lists it. Rejected.

## Tradeoffs and consequences

- A conversation that holds an image or a document runs its later calls one
  at a time, because a harness resends its history. That costs parallelism,
  such as parallel subagents, not budget.
- Claude Code tool loops with extended thinking stay bounded. No request in
  the repository's verifier fixtures carries thinking, so
  `testdata/harness-request-shapes.json` adds one built from the documented
  shape, not captured. The fixtures' text, tool and thinking shapes stay
  bounded, and `TestRecordedHarnessRequestShapesKeepTheirReservations` holds
  them to it.
- If a replayed thinking block is billed for more tokens than its bytes, each
  parallel bounded call that carries one under-reserves by the difference,
  which settles as `exceeded`.
- Codex's `additional_tools` input item and `namespace` tool type are not in
  the schema. Codex sends no output bound, so its calls were already
  unbounded.
- The 1,000-token allowance is an estimate that can go stale. If a provider's
  hidden tool prompt grows past it, each parallel bounded call under-reserves
  by the difference, which settles as `exceeded`.
- Bounded reservations are slightly larger for requests with tools.
- A provider-run tool call that is interrupted is charged more than before:
  its whole reservation instead of a bytes estimate.

## Revisit when

- A harness's ordinary requests start carrying a kind outside the schema and
  their calls serialise: decide whether that kind is text, citing the
  provider's billing documentation.
- A provider documents a larger hidden tool prompt than the allowance.
- A bounded call's provider-reported usage exceeds its reservation, for
  example one that replays thinking. The gateway audits such a call with
  `endReason` `exceeded` and its `inputTokens` and `outputTokens`. The record
  doesn't say whether the call was bounded or what it reserved, so an
  unbounded call that overruns its reservation looks the same.
- Anthropic documents how many input tokens a replayed thinking block is
  billed for, or that it is billed for more than its bytes.
- Providers report per-request input before the stream, so a reservation
  could follow measured input rather than an estimate.

## Amendment: stored threads and several passes

Added 2026-12-19. The provider pages cited were read that day.

The closed schema covers content, not the request's other top-level fields,
and settlement read only the top-level counts of Anthropic's `usage`. Two
Messages features passed through those gaps:

- [Message threads](https://platform.claude.com/docs/en/build-with-claude/message-threads)
  keep the conversation at the provider. A continue request sends only the
  messages since the last response, and threads don't change pricing, so a request of a few
  hundred bytes got a bounded reservation and ran in parallel with others
  while each billed a whole conversation.
- A request can make several model passes. The tokens of a
  [compaction](https://platform.claude.com/docs/en/build-with-claude/compaction-threshold),
  an [advisor](https://platform.claude.com/docs/en/agents-and-tools/tool-use/advisor-tool)
  or a declined attempt before a
  [fallback](https://platform.claude.com/docs/en/build-with-claude/refusals-and-fallback)
  are reported only in `usage.iterations`, and were not charged. A reply that
  is only a summary also ends with the stop reason `compaction`, which the
  gateway didn't know, so it charged that call an estimate.

Decided:

1. **A `thread` is a reference unless it is exactly `{"type": "create"}`.** It
   reserves everything, runs alone, and is charged its whole reservation when
   interrupted. A create request carries its whole conversation, so it is sized
   like any other. Every other form, including one added later, is a reference.
2. **A call is charged the sum of `usage.iterations`.** The provider documents
   the sum as what it bills, and the top-level counts as the sum of some
   entries, so they are not added. Entries that add up to less than the top
   level, can't be read, or are missing when the top level is zero are missing
   usage, which is estimated. The counts are never settled as zero because the
   gateway couldn't read them.
3. **Each pass is priced at the rates of the model that ran it.** One whose
   model has no price, or of a type the gateway doesn't know, is usage the
   price can't price, so it charges the whole reservation
   ([ADR 0081](0081-usage-a-models-price-cannot-price-is-never-free.md)).
   Without a cost cap its tokens are charged.

Alternatives rejected:

- **Refuse these fields**, as `background` is refused. Their usage is reported,
  so it can be charged.
- **Add to the top-level counts only the entries they leave out.** It needs a
  rule for which those are, which differs by feature; the sum needs none.
- **Price an unpriced model's pass at the requested model's rates.** An advisor
  is usually the dearer model, so it would undercharge.

Consequences:

- A bounded reservation still holds one pass: the request's bytes and one
  output bound. A call that compacts at a threshold or falls back can use
  more, which settles as `exceeded`, and parallel calls that do so can pass the
  budget together by those later passes.
- An interrupted call is charged only the passes its stream had reported. An
  advisor's or a fallback's tokens arrive in a later `message_delta`, so an
  interrupt before it under-charges them.

Revisit when harnesses send `context_management` compaction or `fallbacks`
routinely and `exceeded` becomes common: reserve for each pass then.

## Links

- [Reservations and parallel calls](../guides/model-provider-auth.md#reservations-and-parallel-calls)
  and [unverifiable calls](../guides/model-provider-auth.md#unverifiable-calls)
- [Model budgets are not hard spending ceilings](../reference/security-hardening.md#model-budgets-are-not-hard-spending-ceilings)
- `internal/endpoints/model/sizing.go`, `planReservation` in
  `internal/endpoints/model/call.go`
- Tests: `TestImageBearingCallsRunOneAtATime`,
  `TestPlanReservationBoundsOnlyTextSizedContent`,
  `TestOperationSchemasBoundTheirListedKindsOnly`,
  `TestReplayedThinkingReservesItsWholeBlock`,
  `TestRecordedHarnessRequestShapesKeepTheirReservations`,
  `TestProviderToolChargesTheReservationOnInterrupt`,
  `TestContinuedThreadsRunOneAtATime`,
  `TestInterruptedThreadContinuationChargesTheReservation`,
  `TestAnthropicIterationsAreChargedOnce`,
  `TestAnthropicIterationsWithoutAPriceChargeTheReservation`,
  `TestAnthropicIterationsThatAreAmbiguousAreEstimated`

# Issue/Ticket delivery verification

This scenario checks the bounded delivery contract shared by participant events,
Ticket replies, Trigger Outbox rows, retry evidence and settlement. The model is
finite and deliberately abstracts SQLite transactions, native Session execution,
network transport and operator reconciliation. It keeps the event or outbox
identity, attempt evidence, ordering and generation fences that are observable
through the Core APIs.

## Properties

| Property | Model invariant | Implementation anchors | Replay |
| --- | --- | --- | --- |
| One business settlement per logical event | `AtMostOneSettlement` | `server.finishInternalBatch`, `delivery.ChangeOutbox` | `TestIssueTicketDeliveryInternalEventReplay`, `TestIssueTicketDeliveryOutboxReplay` |
| Retry does not repeat an irreversible effect | `NoDuplicateSideEffect` | `server.admitInternalBatch`, `delivery.enqueueOutboxFailure` | `TestBindingRecoveryRestart`, `TestIssueTicketDeliveryOutboxReplay` |
| Participant, Outbox and delivery order remain traceable | `TraceableOrder` | `server.selectInternalBatch`, `delivery.Reply`, `delivery.ListOutboxDelivery`, `delivery.ChangeOutbox` | Both delivery replays above |
| A late reply cannot close newer Ticket work | `LateReplyGenerationSafe` | `ticket.Reply`, `ticket.CurrentBound`, `server.awaitingDispatch` | `TestIssueTicketLateReplyGeneration` |
| Failed expansion preserves the raw event and leaves it unsettled | `ReferenceFailurePreserved` | `server.selectInternalBatch`, `loadStructuredTriggerMessage` | `TestIssueTicketReferenceExpansionFailurePreservesEvent` |
| Confirmed delivery survives a stale unknown receipt | `ConfirmedNotResent` | `delivery.ChangeOutbox` | `TestIssueTicketDeliveryOutboxReplay` |

## Fault controls

Each entry in `checks.json` pairs a TLC counterexample with a Go overlay on
the production owner and a specific failure message.

- `duplicate` overwrites a delivered outcome. `wrongAttempt` writes before
  the real receipt. `wrongTarget` writes a sibling row sharing the attempt
  when only the first event is passed to settlement.
- Two Router requests carry distinct trigger message IDs. The replay uses
  the event IDs as reply operation IDs and follows the resulting Outbox IDs
  through polling and settlement. `wrongMessage` substitutes the other
  message on confirmation. `lostReceipt` admits a stale unknown result.
- `duplicateNotification` repeats a permanent failure notification for one
  Outbox. `retryReplay` omits the deferral of A when B is admitted, allowing
  A to be submitted again after restart.
- `lateReply` removes the dispatch predicate while keeping the binding check.
  A replies after B is queued and before B is admitted. After B is sent,
  replaying A's operation must leave B waiting until its own reply arrives.
  The test also checks rejection of a retired binding.
- `referenceExpansionFailure` suppresses the selection error. `rawLoss`
  commits deletion despite that error. The normal replay compares persisted
  event and message data, repairs the message and delivers the same event.

## Running

Run from the repository root with TLC 1.7.4 and the mise-managed Go toolchain.

```sh
GO_ROOT=$(mise where go 1.27.4)
PATH="$GO_ROOT/bin:$PATH" \
  TLA2TOOLS="$HOME/.cache/corelease-demo/tla2tools.jar" \
  python3 verification/check.py issueticketdelivery
```

The checker runs the normal TLC model, store replay, process integration replay,
each TLC mutation witness and its Go overlay replay, then reruns the unmodified
replays. Evidence is written below a temporary `mass-issueticketdelivery-*`
directory. Process tests use controlled offline peers and race detection.

## Scope limits

The model bounds the run to two participant events and two outbox rows. It does
not prove arbitrary queue sizes, native Agent semantics, crash points inside a
SQLite transaction, or operator reconciliation policy. Passing this scenario is
offline evidence for the listed functions and tests. It is not real-Agent or
production-channel acceptance.

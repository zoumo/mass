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
| One business settlement per logical event | `AtMostOneSettlement` | `finishInternalBatch`, `changeOutbox`, `enqueueOutboxFailure` | `TestIssueTicketDeliveryInternalEventReplay`, `TestIssueTicketDeliveryOutboxReplay` |
| Retry does not repeat an irreversible effect | `NoDuplicateSideEffect` | `admitInternalBatch`, `finishInternalBatch`, `changeOutbox` | `TestBindingRecoveryRestart`, `TestIssueTicketDeliveryOutboxReplay` |
| Participant, outbox and delivery order remain traceable | `TraceableOrder` | `selectInternalBatch`, `admitInternalBatch`, `listOutboxDelivery` | `TestIssueTicketDeliveryInternalEventReplay`, process replay suite |
| A late reply cannot close a newer Ticket generation | `LateReplyGenerationSafe` | `ticketForBinding`, `currentBoundTicket`, `awaitingDispatch` | `TestIssueTicketLateReplyRejectsRevokedBinding` |
| Reference expansion failure preserves the raw event and leaves it unsettled | `ReferenceFailurePreserved` | `loadStructuredTriggerMessage`, `loadInlineRefs`, `selectInternalBatch` | `TestIssueTicketReferenceExpansionFailurePreservesEvent` |
| Confirmed delivery is never reopened by an old unknown receipt | `ConfirmedNotResent` | `changeOutbox` expected-state and receipt checks | `TestIssueTicketDeliveryOutboxReplay` |

## Fault controls

`checks.json` maps every fault to one model counterexample and one Go mutation.
The controls cover duplicate settlement, late-generation reply admission, stale
unknown receipt, implicit retry replay, wrong attempt settlement and reference
expansion failure. Mutation source paths are explicit so store and process
replays can use different Go packages while sharing one overlay mechanism.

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

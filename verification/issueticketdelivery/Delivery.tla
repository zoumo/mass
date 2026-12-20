------------------------------ MODULE Delivery ------------------------------
EXTENDS Naturals, FiniteSets, Sequences

CONSTANT Fault

E1 == "event-1"
E2 == "event-2"
O1 == "outbox-1"
O2 == "outbox-2"
NoEvent == "none"
NoOutbox == "none"
Events == {E1, E2}
Outboxes == {O1, O2}

VARIABLES eventStatus, attempts, settled, settlementAttempt,
          dispatchLog, dispatchCount,
          outboxStatus, outboxTask, permanent, pulled, due,
          firstPulls, firstPullCount, notifications, confirmedOutbox,
          workGeneration, closedBy, oldReplyPending,
          rawEventStored, expandFailed, refSent

vars == <<eventStatus, attempts, settled, settlementAttempt,
          dispatchLog, dispatchCount,
          outboxStatus, outboxTask, permanent, pulled, due,
          firstPulls, firstPullCount, notifications, confirmedOutbox,
          workGeneration, closedBy, oldReplyPending,
          rawEventStored, expandFailed, refSent>>

EventAt(i) == IF i = 1 THEN E1 ELSE E2
OutboxAt(i) == IF i = 1 THEN O1 ELSE O2

Init ==
    /\ eventStatus = [e \in Events |-> "pending"]
    /\ attempts = [e \in Events |-> 0]
    /\ settled = [e \in Events |-> 0]
    /\ settlementAttempt = [e \in Events |-> 0]
    /\ dispatchLog = [i \in 1..2 |-> NoEvent]
    /\ dispatchCount = 0
    /\ outboxStatus = [o \in Outboxes |-> "pending"]
    /\ outboxTask = [o \in Outboxes |-> 0]
    /\ permanent = [o \in Outboxes |-> FALSE]
    /\ pulled = [o \in Outboxes |-> FALSE]
    /\ due = [o \in Outboxes |-> FALSE]
    /\ firstPulls = [i \in 1..2 |-> NoOutbox]
    /\ firstPullCount = 0
    /\ notifications = 0
    /\ confirmedOutbox = [o \in Outboxes |-> FALSE]
    /\ workGeneration = 1
    /\ closedBy = 0
    /\ oldReplyPending = TRUE
    /\ rawEventStored = TRUE
    /\ expandFailed = FALSE
    /\ refSent = FALSE

DispatchEvent ==
    /\ dispatchCount < 2
    /\ LET e == EventAt(dispatchCount + 1)
       IN /\ eventStatus[e] = "pending"
          /\ dispatchLog' = [dispatchLog EXCEPT ![dispatchCount + 1] = e]
          /\ dispatchCount' = dispatchCount + 1
          /\ eventStatus' = [eventStatus EXCEPT ![e] = "dispatching"]
          /\ attempts' = [attempts EXCEPT ![e] = @ + 1]
          /\ UNCHANGED <<settled, settlementAttempt,
                        outboxStatus, outboxTask, permanent, pulled, due,
                        firstPulls, firstPullCount, notifications, confirmedOutbox,
                        workGeneration, closedBy, oldReplyPending,
                        rawEventStored, expandFailed, refSent>>

RetryEvent(e) ==
    /\ eventStatus[e] = "dispatching"
    /\ attempts[e] < 2
    /\ dispatchCount = 2
    /\ attempts' = [attempts EXCEPT ![e] = @ + 1]
    /\ UNCHANGED <<eventStatus, settled, settlementAttempt, dispatchLog, dispatchCount,
                  outboxStatus, outboxTask, permanent, pulled, due,
                  firstPulls, firstPullCount, notifications, confirmedOutbox,
                  workGeneration, closedBy, oldReplyPending,
                  rawEventStored, expandFailed, refSent>>

SettleEvent(e) ==
    /\ eventStatus[e] = "dispatching"
    /\ settled[e] = 0
    /\ eventStatus' = [eventStatus EXCEPT ![e] = "sent"]
    /\ settled' = [settled EXCEPT ![e] = 1]
    /\ settlementAttempt' = [settlementAttempt EXCEPT ![e] = attempts[e]]
    /\ UNCHANGED <<attempts, dispatchLog, dispatchCount,
                  outboxStatus, outboxTask, permanent, pulled, due,
                  firstPulls, firstPullCount, notifications, confirmedOutbox,
                  workGeneration, closedBy, oldReplyPending,
                  rawEventStored, expandFailed, refSent>>

DuplicateSettlement(e) ==
    /\ Fault = "duplicate"
    /\ eventStatus[e] = "sent"
    /\ settled[e] = 1
    /\ settled' = [settled EXCEPT ![e] = 2]
    /\ UNCHANGED <<eventStatus, attempts, settlementAttempt, dispatchLog, dispatchCount,
                  outboxStatus, outboxTask, permanent, pulled, due,
                  firstPulls, firstPullCount, notifications, confirmedOutbox,
                  workGeneration, closedBy, oldReplyPending,
                  rawEventStored, expandFailed, refSent>>

\* The implementation guard derives the target from the admitted event and
\* its current attempt. A wrong settlement credits a pending generation.
WrongSettlement ==
    /\ Fault = "wrongSettlement"
    /\ eventStatus[E1] = "dispatching"
    /\ eventStatus[E2] = "pending"
    /\ settled[E2] = 0
    /\ settled' = [settled EXCEPT ![E2] = 1]
    /\ settlementAttempt' = [settlementAttempt EXCEPT ![E2] = 0]
    /\ UNCHANGED <<eventStatus, attempts, dispatchLog, dispatchCount,
                  outboxStatus, outboxTask, permanent, pulled, due,
                  firstPulls, firstPullCount, notifications, confirmedOutbox,
                  workGeneration, closedBy, oldReplyPending,
                  rawEventStored, expandFailed, refSent>>

PullNext ==
    /\ firstPullCount < 2
    /\ LET o == OutboxAt(firstPullCount + 1)
       IN /\ outboxStatus[o] = "pending"
          /\ pulled[o] = FALSE
          /\ firstPulls' = [firstPulls EXCEPT ![firstPullCount + 1] = o]
          /\ firstPullCount' = firstPullCount + 1
          /\ pulled' = [pulled EXCEPT ![o] = TRUE]
          /\ UNCHANGED <<eventStatus, attempts, settled, settlementAttempt,
                        dispatchLog, dispatchCount,
                        outboxStatus, outboxTask, permanent, due,
                        notifications, confirmedOutbox,
                        workGeneration, closedBy, oldReplyPending,
                        rawEventStored, expandFailed, refSent>>

ClaimTask(o) ==
    /\ pulled[o]
    /\ outboxTask[o] = 0
    /\ ((outboxStatus[o] = "pending") \/ (outboxStatus[o] = "failed" /\ due[o] /\ ~permanent[o]))
    /\ outboxStatus' = [outboxStatus EXCEPT ![o] = "claimed"]
    /\ outboxTask' = [outboxTask EXCEPT ![o] = 1]
    /\ due' = [due EXCEPT ![o] = FALSE]
    /\ UNCHANGED <<eventStatus, attempts, settled, settlementAttempt,
                  dispatchLog, dispatchCount,
                  permanent, pulled, firstPulls, firstPullCount,
                  notifications, confirmedOutbox,
                  workGeneration, closedBy, oldReplyPending,
                  rawEventStored, expandFailed, refSent>>

RetryableFailure(o) ==
    /\ pulled[o]
    /\ ((outboxStatus[o] = "pending") \/ (outboxStatus[o] = "claimed")
        \/ (outboxStatus[o] = "failed" /\ due[o] /\ ~permanent[o]))
    /\ outboxStatus' = [outboxStatus EXCEPT ![o] = "failed"]
    /\ permanent' = [permanent EXCEPT ![o] = FALSE]
    /\ due' = [due EXCEPT ![o] = FALSE]
    /\ UNCHANGED <<eventStatus, attempts, settled, settlementAttempt,
                  dispatchLog, dispatchCount,
                  outboxTask, pulled, firstPulls, firstPullCount,
                  notifications, confirmedOutbox,
                  workGeneration, closedBy, oldReplyPending,
                  rawEventStored, expandFailed, refSent>>

UnknownOutcome(o) ==
    /\ pulled[o]
    /\ ((outboxStatus[o] = "pending") \/ (outboxStatus[o] = "claimed")
        \/ (outboxStatus[o] = "failed" /\ due[o] /\ ~permanent[o]))
    /\ outboxStatus' = [outboxStatus EXCEPT ![o] = "failed"]
    /\ permanent' = [permanent EXCEPT ![o] = FALSE]
    /\ due' = [due EXCEPT ![o] = FALSE]
    /\ UNCHANGED <<eventStatus, attempts, settled, settlementAttempt,
                  dispatchLog, dispatchCount,
                  outboxTask, pulled, firstPulls, firstPullCount,
                  notifications, confirmedOutbox,
                  workGeneration, closedBy, oldReplyPending,
                  rawEventStored, expandFailed, refSent>>

PermanentFailure(o) ==
    /\ pulled[o]
    /\ (outboxStatus[o] = "pending" \/ outboxStatus[o] = "claimed")
    /\ outboxStatus' = [outboxStatus EXCEPT ![o] = "failed"]
    /\ permanent' = [permanent EXCEPT ![o] = TRUE]
    /\ due' = [due EXCEPT ![o] = FALSE]
    /\ UNCHANGED <<eventStatus, attempts, settled, settlementAttempt,
                  dispatchLog, dispatchCount,
                  outboxTask, pulled, firstPulls, firstPullCount,
                  notifications, confirmedOutbox,
                  workGeneration, closedBy, oldReplyPending,
                  rawEventStored, expandFailed, refSent>>

AdvanceRetry(o) ==
    /\ outboxStatus[o] = "failed"
    /\ permanent[o] = FALSE
    /\ due[o] = FALSE
    /\ outboxStatus' = outboxStatus
    /\ UNCHANGED <<eventStatus, attempts, settled, settlementAttempt,
                  dispatchLog, dispatchCount,
                  outboxTask, permanent, pulled,
                  firstPulls, firstPullCount, notifications, confirmedOutbox,
                  workGeneration, closedBy, oldReplyPending,
                  rawEventStored, expandFailed, refSent>>
    /\ due' = [due EXCEPT ![o] = TRUE]

SettleSent(o) ==
    /\ pulled[o]
    /\ ~permanent[o]
    /\ ((outboxStatus[o] = "pending") \/ (outboxStatus[o] = "claimed")
        \/ (outboxStatus[o] = "failed" /\ due[o]))
    /\ outboxStatus' = [outboxStatus EXCEPT ![o] = "sent"]
    /\ due' = [due EXCEPT ![o] = FALSE]
    /\ confirmedOutbox' = [confirmedOutbox EXCEPT ![o] = TRUE]
    /\ UNCHANGED <<eventStatus, attempts, settled, settlementAttempt,
                  dispatchLog, dispatchCount,
                  outboxTask, permanent, pulled,
                  firstPulls, firstPullCount, notifications,
                  workGeneration, closedBy, oldReplyPending,
                  rawEventStored, expandFailed, refSent>>

NotifyFailure(o) ==
    /\ outboxStatus[o] = "failed"
    /\ permanent[o]
    /\ ((notifications = 0) \/ (Fault = "retryReplay" /\ notifications = 1))
    /\ notifications' = notifications + 1
    /\ UNCHANGED <<eventStatus, attempts, settled, settlementAttempt,
                  dispatchLog, dispatchCount,
                  outboxStatus, outboxTask, permanent, pulled, due,
                  firstPulls, firstPullCount, confirmedOutbox,
                  workGeneration, closedBy, oldReplyPending,
                  rawEventStored, expandFailed, refSent>>

\* A stale unknown receipt moves a confirmed row back into the retry set.
ReopenConfirmed(o) ==
    /\ Fault = "lostReceipt"
    /\ confirmedOutbox[o]
    /\ outboxStatus[o] = "sent"
    /\ outboxStatus' = [outboxStatus EXCEPT ![o] = "failed"]
    /\ due' = [due EXCEPT ![o] = TRUE]
    /\ UNCHANGED <<eventStatus, attempts, settled, settlementAttempt,
                  dispatchLog, dispatchCount,
                  outboxTask, permanent, pulled,
                  firstPulls, firstPullCount, notifications, confirmedOutbox,
                  workGeneration, closedBy, oldReplyPending,
                  rawEventStored, expandFailed, refSent>>

StartNextWork ==
    /\ workGeneration = 1
    /\ closedBy = 0
    /\ workGeneration' = 2
    /\ UNCHANGED <<eventStatus, attempts, settled, settlementAttempt,
                  dispatchLog, dispatchCount,
                  outboxStatus, outboxTask, permanent, pulled, due,
                  firstPulls, firstPullCount, notifications, confirmedOutbox,
                  closedBy, oldReplyPending,
                  rawEventStored, expandFailed, refSent>>

CurrentReply ==
    /\ workGeneration = 2
    /\ closedBy = 0
    /\ oldReplyPending
    /\ closedBy' = 2
    /\ oldReplyPending' = FALSE
    /\ UNCHANGED <<eventStatus, attempts, settled, settlementAttempt,
                  dispatchLog, dispatchCount,
                  outboxStatus, outboxTask, permanent, pulled, due,
                  firstPulls, firstPullCount, notifications, confirmedOutbox,
                  workGeneration, rawEventStored, expandFailed, refSent>>

LateReply ==
    /\ Fault = "lateReply"
    /\ workGeneration = 2
    /\ oldReplyPending
    /\ closedBy = 0
    /\ closedBy' = 1
    /\ oldReplyPending' = FALSE
    /\ UNCHANGED <<eventStatus, attempts, settled, settlementAttempt,
                  dispatchLog, dispatchCount,
                  outboxStatus, outboxTask, permanent, pulled, due,
                  firstPulls, firstPullCount, notifications, confirmedOutbox,
                  workGeneration, rawEventStored, expandFailed, refSent>>

ExpandFailure ==
    /\ rawEventStored
    /\ ~expandFailed
    /\ ~refSent
    /\ expandFailed' = TRUE
    /\ refSent' = (Fault = "referenceExpansionFailure")
    /\ UNCHANGED <<eventStatus, attempts, settled, settlementAttempt,
                  dispatchLog, dispatchCount,
                  outboxStatus, outboxTask, permanent, pulled, due,
                  firstPulls, firstPullCount, notifications, confirmedOutbox,
                  workGeneration, closedBy, oldReplyPending,
                  rawEventStored>>

RepairReference ==
    /\ expandFailed
    /\ rawEventStored
    /\ expandFailed' = FALSE
    /\ UNCHANGED <<eventStatus, attempts, settled, settlementAttempt,
                  dispatchLog, dispatchCount,
                  outboxStatus, outboxTask, permanent, pulled, due,
                  firstPulls, firstPullCount, notifications, confirmedOutbox,
                  workGeneration, closedBy, oldReplyPending,
                  rawEventStored, refSent>>

DeliverReference ==
    /\ rawEventStored
    /\ ~expandFailed
    /\ ~refSent
    /\ refSent' = TRUE
    /\ UNCHANGED <<eventStatus, attempts, settled, settlementAttempt,
                  dispatchLog, dispatchCount,
                  outboxStatus, outboxTask, permanent, pulled, due,
                  firstPulls, firstPullCount, notifications, confirmedOutbox,
                  workGeneration, closedBy, oldReplyPending,
                  rawEventStored, expandFailed>>

Next ==
    \/ DispatchEvent
    \/ \E e \in Events : RetryEvent(e) \/ SettleEvent(e) \/ DuplicateSettlement(e)
    \/ WrongSettlement
    \/ PullNext
    \/ \E o \in Outboxes : ClaimTask(o) \/ RetryableFailure(o) \/ UnknownOutcome(o)
       \/ PermanentFailure(o) \/ AdvanceRetry(o) \/ SettleSent(o)
       \/ NotifyFailure(o) \/ ReopenConfirmed(o)
    \/ StartNextWork \/ CurrentReply \/ LateReply
    \/ ExpandFailure \/ RepairReference \/ DeliverReference
    \/ UNCHANGED vars

Spec == Init /\ [][Next]_vars

AtMostOneSettlement == \A e \in Events : settled[e] <= 1

NoDuplicateSideEffect == notifications <= 1

TraceableOrder ==
    /\ \A i \in 1..dispatchCount : dispatchLog[i] = EventAt(i)
    /\ \A e \in Events :
          settled[e] > 0 =>
            eventStatus[e] = "sent"
            /\ settlementAttempt[e] > 0
            /\ settlementAttempt[e] <= attempts[e]
    /\ \A i \in 1..firstPullCount : firstPulls[i] = OutboxAt(i)
    /\ \A o \in Outboxes :
          (outboxStatus[o] \in {"claimed", "sent"} \/ permanent[o]) => pulled[o]

LateReplyGenerationSafe == closedBy = 0 \/ closedBy = workGeneration

ReferenceFailurePreserved ==
    rawEventStored /\ (expandFailed => ~refSent)

ConfirmedNotResent ==
    \A o \in Outboxes : confirmedOutbox[o] => outboxStatus[o] = "sent"
=============================================================================

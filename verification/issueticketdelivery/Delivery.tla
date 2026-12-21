------------------------------ MODULE Delivery ------------------------------
EXTENDS Naturals, Sequences
CONSTANT Fault

Events == 1..2
Other(e) == 3 - e
Message(e) == IF e = 1 THEN "mass-m1" ELSE "mass-m2"
Outbox(e) == IF e = 1 THEN "o1" ELSE "o2"
Outboxes == {Outbox(e) : e \in Events}

VARIABLES batch, outcomes, replies, pulls, status, notifications, receipts,
          recovery, work, reference

pipeline == <<batch, outcomes, replies, pulls, status, notifications, receipts>>
vars == <<pipeline, recovery, work, reference>>

Init ==
    /\ batch = <<>>
    /\ outcomes = [e \in Events |-> <<>>]
    /\ replies = <<>>
    /\ pulls = <<>>
    /\ status = [o \in Outboxes |-> "pending"]
    /\ notifications = [o \in Outboxes |-> 0]
    /\ receipts = [o \in Outboxes |-> <<>>]
    /\ recovery = [phase |-> "idle", deferredBy |-> "", sends |-> 0]
    /\ work = [latest |-> 1, queued |-> 1, recorded |-> 0, closedBy |-> 0]
    /\ reference = [phase |-> "malformed", raw |-> TRUE, admitted |-> FALSE]

\* Two ordered participants share one admitted attempt. The receipt target
\* and attempt below are incoming evidence, independent of the row updated.
Admit ==
    /\ batch = <<>>
    /\ batch' = [e \in Events |-> [event |-> e, message |-> Message(e), attempt |-> "shared"]]
    /\ UNCHANGED <<outcomes, replies, pulls, status, notifications, receipts>>

Record(target, row, attempt) ==
    /\ batch # <<>>
    /\ outcomes[row] = <<>>
    /\ outcomes[target] = <<>>
    /\ row = target \/ Fault = "wrongTarget"
    /\ attempt = batch[row].attempt \/ Fault = "wrongAttempt"
    /\ outcomes' = [outcomes EXCEPT ![row] = <<[event |-> target, id |-> attempt, result |-> "delivered"]>>]
    /\ UNCHANGED <<batch, replies, pulls, status, notifications, receipts>>

Duplicate(e) ==
    /\ Fault = "duplicate"
    /\ Len(outcomes[e]) = 1
    /\ outcomes' = [outcomes EXCEPT ![e] = Append(@, [event |-> e, id |-> "shared", result |-> "blocked_unknown"])]
    /\ UNCHANGED <<batch, replies, pulls, status, notifications, receipts>>

Enqueue ==
    /\ \A e \in Events : Len(outcomes[e]) = 1
    /\ Len(replies) < 2
    /\ LET i == Len(replies) + 1
       IN replies' = Append(replies, [event |-> batch[i].event, message |-> batch[i].message, outbox |-> Outbox(i)])
    /\ UNCHANGED <<batch, outcomes, pulls, status, notifications, receipts>>

Pull ==
    /\ Len(pulls) < Len(replies)
    /\ pulls' = Append(pulls, replies[Len(pulls)+1])
    /\ UNCHANGED <<batch, outcomes, replies, status, notifications, receipts>>

\* A claim retains the row identity through unknown, retry and final result.
Change(i, result) ==
    LET item == pulls[i]
        o == item.outbox
        prior == status[o]
        final == result \in {"sent", "permanent"}
        message == IF Fault = "wrongMessage" /\ result = "sent"
                   THEN Message(Other(item.event)) ELSE item.message
    IN /\ CASE prior = "pending" -> result \in {"claimed", "permanent", "sent"}
            [] prior = "claimed" -> result \in {"unknown", "retryable", "sent", "permanent"}
            [] prior \in {"unknown", "retryable"} -> result = "due"
            [] prior = "due" -> result \in {"sent", "retryable", "permanent", "unknown"}
            [] OTHER -> prior = "sent" /\ Fault = "lostReceipt" /\ result = "unknown"
       /\ status' = [status EXCEPT ![o] = result]
       /\ receipts' = IF final THEN [receipts EXCEPT ![o] = Append(@,
                        [outbox |-> o, message |-> message, result |-> result])]
                      ELSE receipts
       /\ notifications' = IF result = "permanent" THEN
              [notifications EXCEPT ![o] = @ + (IF Fault = "duplicateNotification" THEN 2 ELSE 1)]
              ELSE notifications
       /\ UNCHANGED <<batch, outcomes, replies, pulls>>

DeliveryStep ==
    \/ Admit
    \/ \E e \in Events : Duplicate(e) \/ Record(e,e,"shared")
                          \/ Record(e,Other(e),"shared") \/ Record(e,e,"foreign")
    \/ Enqueue
    \/ Pull
    \/ \E i \in 1..Len(pulls), r \in {"claimed","unknown","retryable","due","permanent","sent"} : Change(i,r)

\* A was sent before a crash. Admitting B defers A to history across restart.
RecoveryStep ==
    \/ /\ recovery.phase = "idle"
       /\ recovery' = [recovery EXCEPT !.phase = "A missing receipt", !.sends = 1]
    \/ /\ recovery.phase = "A missing receipt"
       /\ recovery' = [recovery EXCEPT !.phase = "B admitted",
                        !.deferredBy = IF Fault = "retryReplay" THEN @ ELSE "B"]
    \/ /\ recovery.phase = "B admitted"
       /\ recovery' = [recovery EXCEPT !.phase = "B sent, restarted"]
    \/ /\ recovery.phase = "B sent, restarted"
       /\ recovery' = [recovery EXCEPT !.phase = "A checked",
                        !.sends = IF recovery.deferredBy = "" THEN @ + 1 ELSE @]

\* The reply records the latest admitted dispatch even if newer work is queued.
WorkStep ==
    \/ /\ work.queued = 1
       /\ work' = [work EXCEPT !.queued = 2]
    \/ /\ work.queued = 2 /\ work.recorded = 0
       /\ work' = [work EXCEPT !.recorded = work.latest]
    \/ /\ work.latest < work.queued /\ work.recorded = 1
       /\ work' = [work EXCEPT !.latest = work.queued]
    \/ /\ work.latest = 2 /\ work.closedBy = 0
       /\ work.recorded = work.latest \/ Fault = "lateReply"
       /\ work' = [work EXCEPT !.closedBy = work.recorded]
    \/ /\ work.latest = 2 /\ work.closedBy = 0 /\ work.recorded = 1
       /\ work' = [work EXCEPT !.recorded = work.latest]

ReferenceStep ==
    \/ /\ reference.phase = "malformed"
       /\ reference' = [phase |-> "failed", raw |-> Fault # "rawLoss", admitted |-> Fault = "referenceExpansionFailure"]
    \/ /\ reference.phase = "failed" /\ reference.raw
       /\ reference' = [reference EXCEPT !.phase = "repaired"]
    \/ /\ reference.phase = "repaired"
       /\ reference' = [reference EXCEPT !.phase = "sent", !.admitted = TRUE]

Next ==
    \/ DeliveryStep /\ UNCHANGED <<recovery, work, reference>>
    \/ RecoveryStep /\ UNCHANGED <<pipeline, work, reference>>
    \/ WorkStep /\ UNCHANGED <<pipeline, recovery, reference>>
    \/ ReferenceStep /\ UNCHANGED <<pipeline, recovery, work>>
    \/ UNCHANGED vars

Spec == Init /\ [][Next]_vars

AtMostOneSettlement ==
    /\ \A e \in Events : Len(outcomes[e]) <= 1
    /\ \A o \in Outboxes : Len(receipts[o]) <= 1

NoDuplicateSideEffect ==
    /\ \A o \in Outboxes : notifications[o] <= 1
    /\ recovery.sends <= 1

TraceableOrder ==
    /\ \A e \in 1..Len(batch) :
         /\ batch[e].event = e
         /\ \A receipt \in {outcomes[e][j] : j \in 1..Len(outcomes[e])} :
              receipt.event = e /\ receipt.id = batch[e].attempt
    /\ \A i \in 1..Len(replies) :
         /\ outcomes[i][1].result = "delivered"
         /\ replies[i].event = batch[i].event
         /\ replies[i].message = Message(i)
         /\ replies[i].outbox = Outbox(i)
    /\ \A i \in 1..Len(pulls) : pulls[i] = replies[i]
    /\ \A o \in Outboxes :
         \A j \in 1..Len(receipts[o]) :
           \E i \in 1..Len(pulls) :
             /\ receipts[o][j].outbox = o /\ pulls[i].outbox = o
             /\ receipts[o][j].message = pulls[i].message

LateReplyGenerationSafe == work.closedBy = 0 \/ work.closedBy = work.latest
ReferenceFailurePreserved == reference.raw /\ (reference.phase = "failed" => ~reference.admitted)
ConfirmedNotResent ==
    \A o \in Outboxes : Len(receipts[o]) > 0 /\ receipts[o][1].result = "sent" => status[o] = "sent"
=============================================================================

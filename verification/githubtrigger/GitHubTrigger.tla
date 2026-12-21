------------------------ MODULE GitHubTrigger ------------------------
EXTENDS Naturals, FiniteSets
CONSTANT Fault

Accounts == {"A", "B"}
Repos == {"R1", "R2"}
ReadKinds == {"pending", "rate", "delivery", "outbox"}

OtherAccount(a) == IF a = "A" THEN "B" ELSE "A"
OtherRepo(r) == IF r = "R1" THEN "R2" ELSE "R1"

VARIABLES now, pending, failures, retryAt, accepted, coreAccepted, finishes,
          rateUntil, evidence, outboxStatus, outboxCode, outboxRetryAt,
          comments, reads, writes, configAcct, storeAcct, coreAcct, restarts

vars == <<now, pending, failures, retryAt, accepted, coreAccepted, finishes,
          rateUntil, evidence, outboxStatus, outboxCode, outboxRetryAt,
          comments, reads, writes, configAcct, storeAcct, coreAcct, restarts>>

Init ==
    /\ now = 0
    /\ pending = [a \in Accounts |-> IF a = "A" THEN {"R1", "R2"} ELSE {"R1"}]
    /\ failures = [a \in Accounts |-> [r \in Repos |-> 0]]
    /\ retryAt = [a \in Accounts |-> [r \in Repos |-> 0]]
    /\ accepted = [a \in Accounts |-> [r \in Repos |-> 0]]
    /\ coreAccepted = {}
    /\ finishes = {}
    /\ rateUntil = [a \in Accounts |-> IF a = "A" THEN 1 ELSE 0]
    /\ evidence = [a \in Accounts |-> ""]
    /\ outboxStatus = [a \in Accounts |-> "pending"]
    /\ outboxCode = [a \in Accounts |-> ""]
    /\ outboxRetryAt = [a \in Accounts |-> 0]
    /\ comments = [a \in Accounts |-> 0]
    /\ reads = {}
    /\ writes = {}
    /\ configAcct = "A" /\ storeAcct = "A" /\ coreAcct = "A"
    /\ restarts = 0

Slot(a, r) == <<a, r>>

\* A fault projects reads to the other account; normal reads stay scoped.
ObservedAccount(a) == IF Fault = "crossAccount" /\ a = "B" THEN "A" ELSE a

\* A fault loses persisted outbox evidence after a restart.
ObservedEvidence(a) == IF Fault = "duplicateDelivery" /\ restarts > 0 THEN "" ELSE evidence[a]

IdentityOK == configAcct = storeAcct /\ coreAcct = storeAcct
AccessAllowed == IdentityOK \/ Fault = "oldCredential"

OutboxVisible(a) ==
    outboxStatus[a] = "pending" \/
    (outboxStatus[a] = "failed" /\ outboxRetryAt[a] > 0 /\ now >= outboxRetryAt[a])

DeliveryReads(a) ==
    {<<a, ObservedAccount(a), "pending">>, <<a, ObservedAccount(a), "delivery">>}

OutboxReads(a) ==
    {<<a, ObservedAccount(a), "outbox">>, <<a, ObservedAccount(a), "rate">>}

Quiet(a) == pending[a] = {} /\ outboxStatus[a] = "sent" /\ comments[a] = 1

\* A missing repository predicate removes the other repository's pending row.
RemovedRepo(r) == IF Fault = "wrongRepository" THEN OtherRepo(r) ELSE r

AdvanceTime ==
    /\ now < 2
    /\ now' = now + 1
    /\ UNCHANGED <<pending, failures, retryAt, accepted, coreAccepted, finishes,
                   rateUntil, evidence, outboxStatus, outboxCode, outboxRetryAt,
                   comments, reads, writes, configAcct, storeAcct, coreAcct, restarts>>

ReadAccount(a) ==
    /\ configAcct = a
    /\ reads' = reads \cup {<<a, ObservedAccount(a), k>> : k \in ReadKinds}
    /\ UNCHANGED <<now, pending, failures, retryAt, accepted, coreAccepted, finishes,
                   rateUntil, evidence, outboxStatus, outboxCode, outboxRetryAt,
                   comments, writes, configAcct, storeAcct, coreAcct, restarts>>

\* Simulates an old Core client credential left over from account A after a switch to B.
MisbindClient ==
    /\ restarts = 2
    /\ configAcct = "B" /\ storeAcct = "B" /\ coreAcct = "B"
    /\ coreAcct' = "A"
    /\ UNCHANGED <<now, pending, failures, retryAt, accepted, coreAccepted, finishes,
                   rateUntil, evidence, outboxStatus, outboxCode, outboxRetryAt,
                   comments, reads, writes, configAcct, storeAcct, restarts>>

\* Restart keeps persistent state, resets the process identity, and follows
\* A restart -> A to B switch -> B restart -> B to A switch.
Restart ==
    /\ restarts < 4
    /\ IF restarts = 0
       THEN /\ restarts' = 1
            /\ configAcct' = "A" /\ storeAcct' = "A" /\ coreAcct' = "A"
       ELSE IF restarts = 1
       THEN /\ Quiet("A")
            /\ restarts' = 2
            /\ configAcct' = "B" /\ storeAcct' = "B" /\ coreAcct' = "B"
       ELSE IF restarts = 2
       THEN /\ restarts' = 3
            /\ configAcct' = "B" /\ storeAcct' = "B" /\ coreAcct' = "B"
       ELSE /\ Quiet("B")
            /\ restarts' = 4
            /\ configAcct' = "A" /\ storeAcct' = "A" /\ coreAcct' = "A"
    /\ UNCHANGED <<now, pending, failures, retryAt, accepted, coreAccepted, finishes,
                   rateUntil, evidence, outboxStatus, outboxCode, outboxRetryAt,
                   comments, reads, writes>>

SubmitDelivery(a, r) ==
    /\ configAcct = a /\ storeAcct = a
    /\ r \in pending[a]
    /\ now >= retryAt[a][r]
    /\ Slot(a, r) \notin coreAccepted
    /\ AccessAllowed
    /\ coreAccepted' = coreAccepted \cup {Slot(a, r)}
    /\ reads' = reads \cup DeliveryReads(a)
    /\ UNCHANGED <<now, pending, failures, retryAt, accepted, finishes,
                   rateUntil, evidence, outboxStatus, outboxCode, outboxRetryAt,
                   comments, writes, configAcct, storeAcct, coreAcct, restarts>>

RetryDelivery(a, r) ==
    /\ configAcct = a /\ storeAcct = a
    /\ r \in pending[a]
    /\ failures[a][r] = 0
    /\ now >= retryAt[a][r]
    /\ AccessAllowed
    /\ failures' = [failures EXCEPT ![a][r] = 1]
    /\ retryAt' = [retryAt EXCEPT ![a][r] = 2]
    /\ writes' = writes \cup {<<coreAcct, storeAcct, "delivery">>}
    /\ reads' = reads \cup DeliveryReads(a)
    /\ UNCHANGED <<now, pending, accepted, coreAccepted, finishes, rateUntil,
                   evidence, outboxStatus, outboxCode, outboxRetryAt, comments,
                   configAcct, storeAcct, coreAcct, restarts>>

FinishDelivery(a, r) ==
    /\ configAcct = a /\ storeAcct = a
    /\ r \in pending[a]
    /\ Slot(a, r) \in coreAccepted
    /\ RemovedRepo(r) \in pending[a]
    /\ AccessAllowed
    /\ pending' = [pending EXCEPT ![a] = pending[a] \ {RemovedRepo(r)}]
    /\ accepted' = [accepted EXCEPT ![a][r] = accepted[a][r] + 1]
    /\ finishes' = finishes \cup {<<a, RemovedRepo(r), r>>}
    /\ writes' = writes \cup {<<coreAcct, storeAcct, "delivery">>}
    /\ reads' = reads \cup DeliveryReads(a)
    /\ UNCHANGED <<now, failures, retryAt, coreAccepted, rateUntil, evidence,
                   outboxStatus, outboxCode, outboxRetryAt, comments,
                   configAcct, storeAcct, coreAcct, restarts>>

PostOutbox(a) ==
    /\ configAcct = a /\ storeAcct = a
    /\ AccessAllowed
    /\ OutboxVisible(a)
    /\ ObservedEvidence(a) = ""
    /\ now >= rateUntil[a]
    /\ comments[a] < 2
    /\ evidence' = [evidence EXCEPT ![a] = "unknown"]
    /\ comments' = [comments EXCEPT ![a] = comments[a] + 1]
    /\ outboxStatus' = [outboxStatus EXCEPT ![a] = "pending"]
    /\ outboxCode' = [outboxCode EXCEPT ![a] = ""]
    /\ outboxRetryAt' = [outboxRetryAt EXCEPT ![a] = 0]
    /\ writes' = writes \cup {<<coreAcct, storeAcct, "outbox">>}
    /\ reads' = reads \cup OutboxReads(a)
    /\ UNCHANGED <<now, pending, failures, retryAt, accepted, coreAccepted, finishes,
                   rateUntil, configAcct, storeAcct, coreAcct, restarts>>

RateLimited(a) ==
    /\ configAcct = a /\ storeAcct = a
    /\ AccessAllowed
    /\ OutboxVisible(a)
    /\ ObservedEvidence(a) = ""
    /\ now >= rateUntil[a] /\ now < 2
    /\ evidence' = [evidence EXCEPT ![a] = "retryable"]
    /\ rateUntil' = [rateUntil EXCEPT ![a] = 2]
    /\ outboxStatus' = [outboxStatus EXCEPT ![a] = "failed"]
    /\ outboxCode' = [outboxCode EXCEPT ![a] = "github_rate_limited"]
    /\ outboxRetryAt' = [outboxRetryAt EXCEPT ![a] = IF Fault = "rateLimitDrop" THEN 0 ELSE 2]
    /\ writes' = writes \cup {<<coreAcct, storeAcct, "outbox">>}
    /\ reads' = reads \cup OutboxReads(a)
    /\ UNCHANGED <<now, pending, failures, retryAt, accepted, coreAccepted, finishes,
                   comments, configAcct, storeAcct, coreAcct, restarts>>

RetryOutbox(a) ==
    /\ configAcct = a /\ storeAcct = a
    /\ AccessAllowed
    /\ outboxStatus[a] = "failed" /\ outboxRetryAt[a] > 0 /\ now >= outboxRetryAt[a]
    /\ ObservedEvidence(a) = "retryable"
    /\ now >= rateUntil[a]
    /\ comments[a] < 2
    /\ evidence' = [evidence EXCEPT ![a] = "unknown"]
    /\ comments' = [comments EXCEPT ![a] = comments[a] + 1]
    /\ outboxStatus' = [outboxStatus EXCEPT ![a] = "pending"]
    /\ outboxCode' = [outboxCode EXCEPT ![a] = ""]
    /\ outboxRetryAt' = [outboxRetryAt EXCEPT ![a] = 0]
    /\ writes' = writes \cup {<<coreAcct, storeAcct, "outbox">>}
    /\ reads' = reads \cup OutboxReads(a)
    /\ UNCHANGED <<now, pending, failures, retryAt, accepted, coreAccepted, finishes,
                   rateUntil, configAcct, storeAcct, coreAcct, restarts>>

ConfirmOutbox(a) ==
    /\ configAcct = a /\ storeAcct = a
    /\ AccessAllowed
    /\ OutboxVisible(a)
    /\ ObservedEvidence(a) = "unknown"
    /\ comments[a] = 1
    /\ now >= rateUntil[a]
    /\ evidence' = [evidence EXCEPT ![a] = "sent"]
    /\ writes' = writes \cup {<<coreAcct, storeAcct, "outbox">>}
    /\ reads' = reads \cup OutboxReads(a)
    /\ UNCHANGED <<now, pending, failures, retryAt, accepted, coreAccepted, finishes,
                   rateUntil, outboxStatus, outboxCode, outboxRetryAt, comments,
                   configAcct, storeAcct, coreAcct, restarts>>

SettleUnknown(a) ==
    /\ configAcct = a /\ storeAcct = a
    /\ AccessAllowed
    /\ OutboxVisible(a)
    /\ ObservedEvidence(a) = "unknown"
    /\ comments[a] = 1
    /\ now >= rateUntil[a]
    /\ outboxStatus' = [outboxStatus EXCEPT ![a] = "failed"]
    /\ outboxCode' = [outboxCode EXCEPT ![a] = "github_comment_outcome_unknown"]
    /\ outboxRetryAt' = [outboxRetryAt EXCEPT ![a] = 2]
    /\ writes' = writes \cup {<<coreAcct, storeAcct, "outbox">>}
    /\ reads' = reads \cup OutboxReads(a)
    /\ UNCHANGED <<now, pending, failures, retryAt, accepted, coreAccepted, finishes,
                   rateUntil, evidence, comments, configAcct, storeAcct, coreAcct, restarts>>

SettleSent(a) ==
    /\ configAcct = a /\ storeAcct = a
    /\ AccessAllowed
    /\ ObservedEvidence(a) = "sent"
    /\ outboxStatus[a] # "sent"
    /\ OutboxVisible(a)
    /\ outboxStatus' = [outboxStatus EXCEPT ![a] = "sent"]
    /\ outboxCode' = [outboxCode EXCEPT ![a] = ""]
    /\ outboxRetryAt' = [outboxRetryAt EXCEPT ![a] = 0]
    /\ reads' = reads \cup OutboxReads(a)
    /\ UNCHANGED <<now, pending, failures, retryAt, accepted, coreAccepted, finishes,
                   rateUntil, evidence, comments, writes, configAcct, storeAcct, coreAcct, restarts>>

Progress ==
    \/ AdvanceTime
    \/ Restart
    \/ (\E a \in Accounts : \E r \in Repos :
          SubmitDelivery(a, r) \/ FinishDelivery(a, r) \/ RetryDelivery(a, r))
    \/ (\E a \in Accounts :
          PostOutbox(a) \/ RateLimited(a) \/ RetryOutbox(a) \/ ConfirmOutbox(a) \/ SettleSent(a))

Next ==
    \/ Progress
    \/ (\E a \in Accounts : ReadAccount(a) \/ SettleUnknown(a))
    \/ MisbindClient
    \/ UNCHANGED vars

Spec == Init /\ [][Next]_vars /\ WF_vars(Progress)

AccountIsolation == \A r \in reads : r[1] = r[2]
CredentialIsolation == \A w \in writes : w[1] = w[2]
RepositoryBinding == \A f \in finishes : f[2] = f[3]
NoDuplicateComment == \A a \in Accounts : comments[a] <= 1
RateLimitKeepsPending ==
    \A a \in Accounts :
        (outboxStatus[a] = "failed" /\ outboxCode[a] = "github_rate_limited")
        => (outboxRetryAt[a] > 0 /\ evidence[a] = "retryable")
SettledAfterComment ==
    \A a \in Accounts :
        outboxStatus[a] = "sent" => (comments[a] = 1 /\ evidence[a] = "sent")
OneCoreDelivery == \A a \in Accounts : \A r \in Repos : accepted[a][r] <= 1

Settled ==
    /\ restarts = 4
    /\ now = 2
    /\ \A a \in Accounts :
         pending[a] = {} /\ outboxStatus[a] = "sent" /\ comments[a] = 1
Terminates == <>[] Settled

=============================================================================

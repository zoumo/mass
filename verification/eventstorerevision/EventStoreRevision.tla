------------------------------ MODULE EventStoreRevision ------------------------------
EXTENDS Naturals, FiniteSets, Sequences
CONSTANT Fault
VARIABLES phase, nextID, durable, pending, crashDurable, history, applied, snapshot, live, latest, observedLatest
EventIDs == {1, 2, 3}
vars == <<phase, nextID, durable, pending, crashDurable, history, applied, snapshot, live, latest, observedLatest>>
SeqSet(s) == IF Len(s) = 0 THEN {} ELSE {s[i] : i \in 1..Len(s)}
SeqAppend(s, x) == s \o <<x>>
LatestOfSet(s) == IF 3 \in s THEN 3 ELSE IF 2 \in s THEN 2 ELSE IF 1 \in s THEN 1 ELSE 0
RollbackHistory(s) == IF 2 \in s THEN <<2, 1>> ELSE IF 1 \in s THEN <<1>> ELSE <<>>
OrderedDurable(s) == (IF 1 \in s THEN <<1>> ELSE <<>>) \o (IF 2 \in s THEN <<2>> ELSE <<>>) \o (IF 3 \in s THEN <<3>> ELSE <<>>)
Init == /\ phase = "running" /\ nextID = 1 /\ durable = {} /\ pending = {} /\ crashDurable = {} /\ history = <<>> /\ applied = <<>> /\ snapshot = {} /\ live = {} /\ latest = 0 /\ observedLatest = 0
AppendFact == /\ phase = "running" /\ nextID <= 3 /\ pending' = pending \cup {nextID} /\ nextID' = nextID + 1 /\ UNCHANGED <<phase, durable, crashDurable, history, applied, snapshot, live, latest, observedLatest>>
Flush == /\ phase = "running" /\ durable' = durable \cup pending /\ pending' = {} /\ UNCHANGED <<phase, nextID, crashDurable, history, applied, snapshot, live, latest, observedLatest>>
Crash == /\ phase = "running" /\ phase' = "crashed" /\ crashDurable' = (IF Fault = "lost_flush" THEN {} ELSE durable) /\ pending' = {} /\ UNCHANGED <<nextID, durable, history, applied, snapshot, live, latest, observedLatest>>
Recover == /\ phase = "crashed" /\ phase' = "running" /\ durable' = crashDurable /\ pending' = {} /\ UNCHANGED <<nextID, crashDurable, history, applied, snapshot, live, latest, observedLatest>>
Project == /\ phase = "running" /\ applied' = (IF Fault = "duplicate_replay" THEN SeqAppend(OrderedDurable(durable), 1) ELSE OrderedDurable(durable)) /\ history' = (IF Fault = "revision_rollback" THEN RollbackHistory(durable) ELSE OrderedDurable(durable)) /\ snapshot' = (IF (Fault = "old_state") /\ (observedLatest > 0) THEN {1} ELSE IF Fault = "projection_ahead" THEN snapshot \cup pending ELSE durable) /\ live' = durable /\ latest' = (IF (Fault = "old_state") /\ (observedLatest > 0) THEN 0 ELSE LatestOfSet(durable)) /\ observedLatest' = (IF latest' > observedLatest THEN latest' ELSE observedLatest) /\ UNCHANGED <<phase, nextID, durable, pending, crashDurable>>
Read == /\ phase = "running" /\ UNCHANGED vars
Next == AppendFact \/ Flush \/ Crash \/ Recover \/ Project \/ Read
TypeOK == phase \in {"running", "crashed"} /\ nextID \in 1..4 /\ durable \subseteq EventIDs /\ pending \subseteq EventIDs /\ crashDurable \subseteq EventIDs /\ SeqSet(history) \subseteq EventIDs /\ SeqSet(applied) \subseteq EventIDs /\ snapshot \subseteq EventIDs /\ live \subseteq EventIDs /\ latest \in 0..3 /\ observedLatest \in 0..3
DurableSurvivesCrash == phase = "running" \/ durable \subseteq crashDurable
HistoryMonotonic == \A i \in 1..(Len(history)-1) : history[i] < history[i+1]
ProjectionBounded == snapshot \subseteq durable /\ live \subseteq durable
ReplayIdempotent == Len(applied) = Cardinality(SeqSet(applied))
AtMostOnce == Len(history) = Cardinality(SeqSet(history)) /\ snapshot = SeqSet(history) /\ live = SeqSet(history)
LatestDoesNotRevert == latest >= observedLatest /\ latest <= LatestOfSet(durable)
=============================================================================

------------------------- MODULE EventStoreRevision -------------------------
EXTENDS Naturals, FiniteSets, Sequences
CONSTANT Fault
VARIABLES running, wal, durable, flushed, checkpoint, history, snapshot,
          readAt, live, currentSource, savedSource

vars == <<running, wal, durable, flushed, checkpoint, history, snapshot,
          readAt, live, currentSource, savedSource>>

\* A2 has an earlier timestamp than A1. Only WAL order determines recency.
Facts == <<"A1", "B1", "A2">>
Key(id) == IF id = "B1" THEN "B" ELSE "A"
SeqSet(s) == {s[i] : i \in DOMAIN s}
Unique(s) == Len(s) = Cardinality(SeqSet(s))
Prefix(n) == SubSeq(Facts, 1, n)

\* Independent oracle for the first position and latest version of each key.
Expected(n) == IF n = 3 THEN <<"A2", "B1">> ELSE Prefix(n)

Upsert(rows, id) ==
    LET matches == {i \in DOMAIN rows : Key(rows[i]) = Key(id)}
    IN IF matches = {} THEN Append(rows, id)
       ELSE IF Fault = "revision_rollback" THEN rows
       ELSE [rows EXCEPT ![CHOOSE i \in matches : TRUE] = id]

LastCandidate == IF Len(wal) < Len(Facts) THEN Len(wal) + 1 ELSE Len(Facts)

Init ==
    /\ running = TRUE
    /\ wal = <<>>
    /\ durable = 0
    /\ flushed = 0
    /\ checkpoint = 0
    /\ history = <<>>
    /\ snapshot = <<>>
    /\ readAt = 0
    /\ live = <<>>
    /\ currentSource = 1
    /\ savedSource = 1

\* A batch contains two copies of a fresh ID, or retries an existing ID.
\* Only a new WAL write issues a receipt, consumed once before flush.
AppendFact ==
    /\ running
    /\ \E i \in 1..LastCandidate :
        LET id == Facts[i]
            retry == id \in SeqSet(wal)
            \* A retained ID absent from this subscription predates recovery.
            replay == retry /\ id \notin SeqSet(live)
        IN /\ wal' = IF ~retry \/ (replay /\ Fault = "duplicate_replay")
                     THEN Append(wal, id) ELSE wal
           /\ live' = IF retry THEN live
                      ELSE IF Fault = "duplicate_live" THEN live \o <<id, id>>
                      ELSE Append(live, id)
    /\ UNCHANGED <<running, durable, flushed, checkpoint, history, snapshot,
                   readAt, currentSource, savedSource>>

Flush ==
    /\ running
    /\ flushed' = Len(wal)
    /\ durable' = Len(wal)
    /\ UNCHANGED <<running, wal, checkpoint, history, snapshot, readAt,
                   live, currentSource, savedSource>>

Crash ==
    /\ running
    /\ running' = FALSE
    \* A falsely acknowledged flush loses its data on crash.
    /\ wal' = IF Fault = "lost_flush" THEN <<>> ELSE SubSeq(wal, 1, durable)
    /\ live' = <<>>
    /\ UNCHANGED <<durable, flushed, checkpoint, history, snapshot, readAt,
                   currentSource, savedSource>>

Recover ==
    /\ ~running
    /\ running' = TRUE
    /\ UNCHANGED <<wal, durable, flushed, checkpoint, history, snapshot,
                   readAt, live, currentSource, savedSource>>

\* SQLite catches up one durable fact at a time, including after recovery.
ProjectHistory ==
    /\ checkpoint < durable
    /\ history' = Upsert(history, wal[checkpoint + 1])
    /\ checkpoint' = checkpoint + (IF Fault = "projection_ahead" THEN 2 ELSE 1)
    /\ UNCHANGED <<currentSource, savedSource>>

\* The replacement run has already saved its state when a late update arrives.
ProjectState ==
    /\ \/ /\ currentSource = 1
          /\ currentSource' = 2
          /\ savedSource' = 2
       \/ /\ currentSource = 2
          /\ currentSource' = currentSource
          /\ savedSource' = IF Fault = "old_state" THEN 1 ELSE savedSource
    /\ UNCHANGED <<checkpoint, history>>

Project ==
    /\ running
    /\ (ProjectHistory \/ ProjectState)
    /\ UNCHANGED <<running, wal, durable, flushed, snapshot, readAt, live>>

Read ==
    /\ running
    /\ readAt' = checkpoint
    /\ snapshot' = IF Fault = "duplicate_snapshot" /\ Len(history) > 0
                   THEN Append(history, history[1]) ELSE history
    /\ UNCHANGED <<running, wal, durable, flushed, checkpoint, history,
                   live, currentSource, savedSource>>

Next == AppendFact \/ Flush \/ Crash \/ Recover \/ Project \/ Read

TypeOK ==
    /\ running \in BOOLEAN
    /\ {durable, flushed, checkpoint, readAt} \subseteq 0..Len(Facts)
    /\ {currentSource, savedSource} \subseteq {1, 2}
    /\ \A s \in {wal, history, snapshot, live} : s \in Seq(SeqSet(Facts))

\* Only Flush advances the reference. Recovery must preserve it even before
\* the first projection, while later appends may extend the unflushed tail.
DurableSurvivesCrash ==
    /\ durable = flushed
    /\ flushed <= Len(wal)
    /\ SubSeq(wal, 1, flushed) = Prefix(flushed)
    /\ (~running => Len(wal) = flushed)
ReplayIdempotent == Unique(wal) /\ wal = Prefix(Len(wal))
ProjectionBounded == readAt <= checkpoint /\ checkpoint <= durable /\ durable <= Len(wal)
HistoryMonotonic == history = Expected(checkpoint)
HistoryAtMostOnce == Unique(history)
SnapshotAtMostOnce == Unique(snapshot)
LiveAtMostOnce == Unique(live)
ReadConsistent == snapshot = Expected(readAt)
LiveWritten == SeqSet(live) \subseteq SeqSet(wal)
LatestDoesNotRevert == savedSource = currentSource
=============================================================================

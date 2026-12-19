------------------------------ MODULE Binding ------------------------------
EXTENDS Naturals, FiniteSets
CONSTANT Fault

\* One logical owner. Each credential identifies a binding generation.
VARIABLES admitted, missing, available, isolated, idle, replied, requests, operation, phase,
          generation, grants, session, a, b, sendsA, restarts

binding == <<generation, grants, session>>
delivery == <<a, b, sendsA>>
environment == <<missing, available, isolated, idle, replied>>
vars == <<admitted, environment, requests, operation, phase, binding, delivery, restarts>>

Init ==
    /\ missing \in BOOLEAN
    /\ idle \in BOOLEAN /\ replied \in BOOLEAN
    /\ available = FALSE /\ isolated = FALSE
    /\ admitted = {}
    /\ requests = {1, 2} /\ operation = 0
    /\ phase = "ready"
    /\ generation = 1 /\ grants = {1} /\ session = "S1"
    /\ a = "dispatching" /\ b = "pending" /\ sendsA = 1
    /\ restarts = 0

RecoverDependency ==
    /\ ~available
    /\ available' = TRUE
    /\ UNCHANGED <<admitted, missing, isolated, idle, replied, requests, operation, phase, binding, delivery, restarts>>

FenceWriter ==
    /\ ~isolated /\ available /\ missing
    /\ isolated' = TRUE
    /\ UNCHANGED <<admitted, missing, available, idle, replied, requests, operation, phase, binding, delivery, restarts>>

Restart ==
    /\ phase = "ready"
    /\ (restarts = 0 \/ (restarts = 1 /\ b = "sent"))
    /\ restarts' = restarts + 1
    /\ phase' = "pending"
    /\ b' = IF Fault = "drop" /\ b = "pending" THEN "lost" ELSE b
    /\ UNCHANGED <<admitted, environment, requests, operation, binding, a, sendsA>>

\* Both requests hold the original snapshot. A late claim fails revalidation.
Claim(i) ==
    /\ restarts > 0 /\ i \in requests
    /\ requests' = requests \ {i}
    /\ operation' = IF operation = 0 THEN i ELSE operation
    /\ admitted' = IF operation = 0 THEN admitted \cup {i} ELSE admitted
    /\ UNCHANGED <<environment, phase, binding, delivery, restarts>>

\* The forced fault requires a historical Close that will never arrive.
Resume ==
    /\ phase = "pending" /\ operation # 0 /\ available
    /\ (~missing \/ generation = 2)
    /\ ~(Fault = "close" /\ generation = 1)
    /\ phase' = "ready"
    /\ UNCHANGED <<admitted, environment, requests, operation, binding, delivery, restarts>>

Replace ==
    /\ phase = "pending" /\ operation # 0 /\ available /\ missing /\ (isolated \/ (Fault = "idleReply" /\ idle /\ replied))
    /\ generation = 1
    /\ phase' = "candidate"
    /\ generation' = 2
    /\ grants' = IF Fault = "double" THEN grants \cup {2} ELSE {2}
    /\ session' = "unassigned"
    /\ a' = "superseded"
    /\ UNCHANGED <<admitted, environment, requests, operation, b, sendsA, restarts>>

PrepareCandidate ==
    /\ phase = "candidate" /\ available
    /\ phase' = "ready" /\ session' = "S2"
    /\ UNCHANGED <<admitted, environment, requests, operation, generation, grants, delivery, restarts>>

AdmitB ==
    /\ restarts = 1 /\ phase = "ready" /\ b = "pending"
    /\ b' = "dispatching"
    /\ a' = IF a = "dispatching" /\ Fault # "replay" THEN "deferred" ELSE a
    /\ UNCHANGED <<admitted, environment, requests, operation, phase, binding, sendsA, restarts>>

SettleB ==
    /\ b = "dispatching"
    /\ b' = "sent"
    /\ UNCHANGED <<admitted, environment, requests, operation, phase, binding, a, sendsA, restarts>>

RetryA ==
    /\ phase = "ready" /\ b = "sent" /\ a = "dispatching" /\ sendsA = 1
    /\ sendsA' = 2
    /\ UNCHANGED <<admitted, environment, requests, operation, phase, binding, a, b, restarts>>

LateEvidence ==
    /\ a = "deferred"
    /\ a' = "sent"
    /\ UNCHANGED <<admitted, environment, requests, operation, phase, binding, b, sendsA, restarts>>

Progress == Restart \/ (\E i \in requests : Claim(i)) \/ Resume \/ Replace
            \/ PrepareCandidate \/ AdmitB \/ SettleB
Next == Progress \/ RecoverDependency \/ FenceWriter \/ LateEvidence \/ RetryA
        \/ UNCHANGED vars
Spec == Init /\ [][Next]_vars /\ WF_vars(Progress)
        /\ WF_vars(RecoverDependency) /\ WF_vars(FenceWriter)

SingleRecovery == admitted = {} \/ admitted = {operation}
UniqueAuthority == Cardinality(grants) = 1 /\ generation \in grants
SafeReplacement == generation = 2 => isolated /\ a = "superseded" /\ session # "S1"
NoReplay == sendsA = 1
Usable == <>(restarts = 2 /\ phase = "ready" /\ b = "sent" /\ requests = {})
=============================================================================

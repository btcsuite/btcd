----------------------------- MODULE BlockFetch -----------------------------
(***************************************************************************)
(* The scheduling rules of netsync/blockfetch: which peer is asked for which *)
(* block. Time is abstract, so a peer may stall at any moment, and the       *)
(* measured windows are replaced by a constant. The claim is that a single   *)
(* honest peer is enough to get every block, no matter what the others do,   *)
(* and that the blocks in memory stay within the budget, no matter how large *)
(* they are. Requests count every block as small, as if the guess of its     *)
(* size were always too low.                                                 *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, Sequences

CONSTANTS
    Heights,       \* The blocks to download, an interval that starts at 1.
    Peers,         \* All peers.
    Honest,        \* The peers that answer every request correctly, if slowly.
    Short,         \* The peers that have the first block only.
    Large,         \* The blocks of size 2. All others have size 1.
    Window,        \* The most requests in flight from one peer.
    Budget,        \* The memory for blocks.
    RetryStalled,  \* Requests of stalled peers may go to another peer.
    RetryBad,      \* An invalid block is requested again.
    FreeRetry,     \* Another request for the same block costs no memory.
    ReleaseOnDrop, \* Requests of a lost peer are given back.
    Hold,          \* A block that doesn't fit waits, and its peer with it.
    AdmitAlone,    \* Blocks in flight don't keep one that has arrived waiting.
    OweEvicted,    \* A peer still owes a block when its request was given up.
    Replace,       \* Slow peers are replaced, even honest ones.
    Compare,       \* That takes another peer that has delivered.
    Return         \* An honest peer that was replaced is connected again.

ASSUME Honest \subseteq Peers \ Short /\ Honest # {}

VARIABLES
    up,        \* The connected peers.
    stalled,   \* The connected peers that have sent nothing for a while.
    owners,    \* owners[h] is the sequence of peers with a live request.
    inFlight,  \* inFlight[p] is the set of heights that p still has to send.
    todo,      \* The heights to request again.
    next,      \* The first height that was never requested.
    checking,  \* checking[h] is the peer whose block is checked, or None.
    held,      \* The queue of <<peer, height>> that wait for memory.
    have,      \* The heights that are done.
    buffered,  \* The heights whose blocks take up memory.
    delivered  \* The peers with a wanted block since the last replacement.

vars == <<up, stalled, owners, inFlight, todo, next, checking, held, have,
          buffered, delivered>>

None == "none"
Best == Cardinality(Heights)
BestOf(p) == IF p \in Short THEN 1 ELSE Best
Range(s) == {s[i] : i \in DOMAIN s}
Min(S) == CHOOSE x \in S : \A y \in S : x <= y
Requested == {h \in Heights : owners[h] # <<>>}
HeldHeights == {held[i][2] : i \in DOMAIN held}
Waiting == {held[i][1] : i \in DOMAIN held}
Size(h) == IF h \in Large THEN 2 ELSE 1
Weight(S) == Cardinality(S) + Cardinality(S \cap Large)

Init ==
    /\ up = Peers
    /\ stalled = {}
    /\ owners = [h \in Heights |-> <<>>]
    /\ inFlight = [p \in Peers |-> {}]
    /\ todo = {}
    /\ next = 1
    /\ checking = [h \in Heights |-> None]
    /\ held = <<>>
    /\ have = {}
    /\ buffered = {}
    /\ delivered = {}

(* Core.fits. *)
Fits(size) ==
    LET used == Cardinality(Requested) + Weight(buffered \cup HeldHeights)
    IN used = 0 \/ used + size <= Budget

(* Core.affordable. *)
Affordable(h) ==
    \/ FreeRetry /\ h \in Requested
    \/ Fits(1)

(* Core.admits. *)
Admits(size) ==
    LET used == Weight(buffered) +
                (IF AdmitAlone THEN 0 ELSE Cardinality(Requested))
    IN used = 0 \/ used + size <= Budget

(* Core.request: a third owner replaces the first, which still owes the block. *)
Ask(p, h) ==
    LET old == owners[h]
        evict == Len(old) = 2
    IN /\ owners' = [owners EXCEPT ![h] =
                        Append(IF evict THEN Tail(old) ELSE old, p)]
       /\ inFlight' = [q \in Peers |->
                        IF q = p THEN inFlight[q] \cup {h}
                        ELSE IF ~OweEvicted /\ evict /\ q = old[1] THEN inFlight[q] \ {h}
                        ELSE inFlight[q]]
       /\ todo' = todo \ {h}
       /\ next' = IF h = next THEN next + 1 ELSE next
       /\ UNCHANGED <<up, stalled, checking, held, have, buffered,
                      delivered>>

(* Core.assign and Core.pick. *)
Assign(p) ==
    /\ p \in up \ stalled
    /\ Cardinality(inFlight[p]) < Window
    /\ \/ /\ todo # {}
          /\ Min(todo) \notin inFlight[p]
          /\ Min(todo) <= BestOf(p)
          /\ Affordable(Min(todo))
          /\ Ask(p, Min(todo))
       \/ /\ todo = {}
          /\ next <= BestOf(p)
          /\ Affordable(next)
          /\ Ask(p, next)
       \/ /\ todo = {}
          /\ next > Best
          /\ held = <<>>
          /\ \E h \in Heights :
                /\ Len(owners[h]) = 1
                /\ owners[h][1] # p
                /\ h \notin inFlight[p]
                /\ h <= BestOf(p)
                /\ Affordable(h)
                /\ Ask(p, h)

(* Core.arrived. A block goes into the queue, or is dropped if it is known or if *)
(* nobody was asked for it and it doesn't fit.                                   *)
Arrive(p, h) ==
    /\ p \in up \ Waiting
    /\ h \in inFlight[p]
    /\ inFlight' = [inFlight EXCEPT ![p] = @ \ {h}]
    /\ stalled' = stalled \ {p}
    /\ LET resumed == IF p \in stalled
                      THEN {g \in inFlight[p] : p \in Range(owners[g])}
                      ELSE {}
       IN IF \/ h \in have \cup HeldHeights
             \/ checking[h] # None
             \/ h \notin Requested /\ ~Fits(Size(h))
          THEN /\ todo' = todo \ resumed
               /\ UNCHANGED <<owners, held, checking, buffered, delivered>>
          ELSE /\ owners' = [owners EXCEPT ![h] = <<>>]
               /\ delivered' = IF Replace THEN delivered \cup {p}
                               ELSE delivered
               /\ todo' = todo \ (resumed \cup {h})
               /\ IF Hold
                  THEN /\ held' = Append(held, <<p, h>>)
                       /\ UNCHANGED <<checking, buffered>>
                  ELSE /\ checking' = [checking EXCEPT ![h] = p]
                       /\ buffered' = buffered \cup {h}
                       /\ UNCHANGED held
    /\ UNCHANGED <<up, next, have>>

(* Core.admit. The code does this in the same step as what makes it possible. *)
Admit ==
    /\ held # <<>>
    /\ LET p == held[1][1]
           h == held[1][2]
       IN /\ Admits(Size(h))
          /\ checking' = [checking EXCEPT ![h] = p]
          /\ buffered' = buffered \cup {h}
    /\ held' = Tail(held)
    /\ UNCHANGED <<up, stalled, owners, inFlight, todo, next, have, delivered>>

(* Core.forget, as a function of the state in which it runs. *)
Forget(p, base) ==
    LET left == [h \in Heights |-> SelectSeq(owners[h], LAMBDA q : q # p)]
        lost == {h \in inFlight[p] :
                    /\ p \in Range(owners[h])
                    /\ \A q \in Range(left[h]) : q \in stalled}
        dropped == {held[i][2] : i \in {j \in DOMAIN held : held[j][1] = p}}
    IN /\ up' = up \ {p}
       /\ stalled' = stalled \ {p}
       /\ owners' = left
       /\ inFlight' = [inFlight EXCEPT ![p] = {}]
       /\ held' = SelectSeq(held, LAMBDA e : e[1] # p)
       /\ todo' = base \cup dropped \cup (IF ReleaseOnDrop THEN lost ELSE {})

(* Core.checked. *)
Check(h) ==
    /\ checking[h] # None
    /\ checking' = [checking EXCEPT ![h] = None]
    /\ LET p == checking[h] IN
       \/ /\ have' = have \cup {h}
          /\ UNCHANGED <<up, stalled, owners, inFlight, todo, next, held,
                         buffered, delivered>>
       \/ /\ p \notin Honest
          /\ buffered' = buffered \ {h}
          /\ UNCHANGED delivered
          /\ LET base == IF RetryBad THEN todo \cup {h} ELSE todo
             IN IF p \in up THEN Forget(p, base)
                ELSE /\ todo' = base
                     /\ UNCHANGED <<up, stalled, owners, inFlight, held>>
          /\ UNCHANGED <<next, have>>

Release(h) ==
    /\ h \in buffered \cap have
    /\ buffered' = buffered \ {h}
    /\ UNCHANGED <<up, stalled, owners, inFlight, todo, next, checking, held,
                   have, delivered>>

(* A peer with requests is silent for StallAfter, though it may send. An honest *)
(* one can be that slow too.                                                    *)
Stall(p) ==
    /\ p \in (up \ stalled) \ Waiting
    /\ inFlight[p] # {}
    /\ stalled' = stalled \cup {p}
    /\ todo' = todo \cup
        (IF RetryStalled
         THEN {h \in inFlight[p] :
                /\ p \in Range(owners[h])
                /\ \A q \in Range(owners[h]) : q \in stalled \cup {p}}
         ELSE {})
    /\ UNCHANGED <<up, owners, inFlight, next, checking, held, have, buffered,
                   delivered>>

(* A peer leaves, or is dropped after it was silent for DropAfter. *)
Leave(p) ==
    /\ p \in up \ Honest
    /\ Forget(p, todo)
    /\ UNCHANGED <<next, checking, have, buffered, delivered>>

(* Core.tick: a peer whose chain has nothing that is missing is dropped. *)
Useless(p) ==
    /\ p \in up
    /\ 1..BestOf(p) \subseteq have
    /\ have # Heights

DropUseless(p) ==
    /\ Useless(p)
    /\ Forget(p, todo)
    /\ UNCHANGED <<next, checking, have, buffered, delivered>>

(* Core.review: any peer may turn out to be the slowest, also an honest one, but *)
(* only in comparison with one that has sent something since the last time. The  *)
(* speeds themselves are not modeled.                                           *)
Review(p) ==
    /\ Replace
    /\ p \in up
    /\ Compare => delivered \ {p} # {}
    /\ delivered' = {}
    /\ Forget(p, todo)
    /\ UNCHANGED <<next, checking, have, buffered>>

(* The dialer finds another honest peer in the end. Without a new name for it, it *)
(* looks like the old one has returned.                                          *)
Reconnect(p) ==
    /\ Return
    /\ p \in Honest \ up
    /\ up' = up \cup {p}
    /\ UNCHANGED <<stalled, owners, inFlight, todo, next, checking, held, have,
                   buffered, delivered>>

Next ==
    \/ \E p \in Peers : Assign(p) \/ Stall(p) \/ Leave(p) \/ DropUseless(p)
                     \/ Review(p) \/ Reconnect(p)
    \/ \E p \in Peers, h \in Heights : Arrive(p, h)
    \/ \E h \in Heights : Check(h) \/ Release(h)
    \/ Admit

(* The core and the honest peers make progress, and a silent peer is noticed. *)
(* Nothing says that a stalled peer is ever dropped, so completion must not   *)
(* depend on it.                                                              *)
Fairness ==
    /\ \A p \in Peers : WF_vars(Assign(p)) /\ WF_vars(DropUseless(p))
    /\ \A p \in Honest, h \in Heights : WF_vars(Arrive(p, h))
    /\ \A h \in Heights : WF_vars(Check(h)) /\ WF_vars(Release(h))
    /\ WF_vars(Admit)
    /\ \A p \in Honest : WF_vars(Reconnect(p))
    /\ \A p \in Peers \ Honest : WF_vars(Stall(p))

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------

(* Core.Verify. *)
Placed ==
    \A h \in Heights :
        LET in == <<h \in have, checking[h] # None, owners[h] # <<>>,
                    h \in todo /\ owners[h] = <<>>, h >= next,
                    h \in HeldHeights>>
        IN Cardinality({i \in 1..6 : in[i]}) = 1

OwnersValid ==
    \A h \in Heights :
        /\ Len(owners[h]) <= 2
        /\ Cardinality(Range(owners[h])) = Len(owners[h])
        /\ \A p \in Range(owners[h]) : p \in up /\ h \in inFlight[p]

TodoIffStalled ==
    \A h \in Heights : owners[h] # <<>> =>
        (h \in todo <=> Range(owners[h]) \subseteq stalled)

(* Core.Verify again: a stall ends with a block, so the peer must owe one. *)
StalledOwes == \A p \in stalled : inFlight[p] # {}

(* Each peer has at most one block that waits. *)
HeldOnce ==
    /\ Waiting \subseteq up
    /\ Cardinality(Waiting) = Len(held)

(* The bound that Config.MaxBytes promises. *)
MemoryBound == Weight(buffered) <= Budget \/ Cardinality(buffered) = 1

WithinLimits ==
    /\ Cardinality(Requested) + Cardinality(buffered) + Len(held) <= Budget
    /\ \A p \in Peers : Cardinality(inFlight[p]) <= Window

Complete == <>(have = Heights)
=============================================================================

------------------------------- MODULE Dialer -------------------------------
(***************************************************************************)
(* The rules of netsync/dialer: which nodes get a connection. The random    *)
(* choice of a node is any choice here, and a node that is left alone for a *)
(* while can't be told from one that isn't chosen. The claims are that no   *)
(* network group gets more connections than allowed, and that the honest    *)
(* nodes get theirs, no matter how many others there are.                   *)
(***************************************************************************)
EXTENDS Integers, FiniteSets

CONSTANTS
    Honest,      \* The good nodes, each in a group of its own.
    Evil,        \* The nodes of the attacker.
    EvilGroups,  \* The groups that these are in. Some have a good node too.
    Slots,       \* The most connections.
    PerGroup,    \* The most connections to one group.
    Limit,       \* The limit for groups is in force.
    EndUseless   \* A connection to a bad node ends some time.

ASSUME Cardinality(Honest) <= Slots

(* The good nodes are their own group. An evil node can be in any group that   *)
(* the attacker has, which includes that of a good node.                       *)
VARIABLES
    group,  \* The group of each evil node, chosen by the attacker once.
    open    \* The nodes that have a connection or an attempt.

vars == <<group, open>>

Nodes == Honest \cup Evil
GroupOf(n) == IF n \in Honest THEN n ELSE group[n]
InGroup(g) == {n \in open : GroupOf(n) = g}

Init ==
    /\ group \in [Evil -> EvilGroups]
    /\ open = {}

(* Core.pick with Core.allowed. *)
Dial(n) ==
    /\ n \notin open
    /\ Cardinality(open) < Slots
    /\ Limit => Cardinality(InGroup(GroupOf(n))) < PerGroup
    /\ open' = open \cup {n}
    /\ UNCHANGED group

(* An honest node is taken to stay, once it is connected. *)
Close(n) ==
    /\ n \in open \ Honest
    /\ open' = open \ {n}
    /\ UNCHANGED group

Next == \E n \in Nodes : Dial(n) \/ Close(n)

(* A random choice picks everything that can be picked again and again. That a  *)
(* connection to a bad node ends is up to netsync/blockfetch, which drops peers *)
(* that are silent, that lie, or whose chain is too short.                      *)
Fairness ==
    /\ \A n \in Honest : SF_vars(Dial(n))
    /\ EndUseless => \A n \in Evil : WF_vars(Close(n))

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------

GroupLimit == \A n \in open : Cardinality(InGroup(GroupOf(n))) <= PerGroup

SlotLimit == Cardinality(open) <= Slots

(* The attacker can't take more slots than it has groups. *)
EvilShare ==
    Cardinality(open \cap Evil) <= PerGroup * Cardinality(EvilGroups)

Connected == <>[](Honest \subseteq open)
=============================================================================

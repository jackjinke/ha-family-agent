# HA Family Agent

Domain language for a multi-room, multi-member household voice AI system integrated with Home Assistant.

## Spatial Topology & Wake

**Household**:
A single home deployment governed by one shared configuration, one Home Assistant instance, and one **Guard Policy**.
_Avoid_: Tenant, family instance, site

**Room**:
A named physical space mapped to a Home Assistant Area that contains zero, one, or more **Nodes**.
_Avoid_: Zone, location, area

**Node**:
A dedicated physical voice hardware unit placed in a **Room** that detects the local wake word, captures speech, and plays spoken output.
_Avoid_: Satellite, speaker, device, endpoint

**Acoustic Group**:
A set of **Nodes** whose microphones can hear the same utterance (for example, multiple **Nodes** in an open-plan living/dining space) and therefore participate in **Wake Arbitration**.
_Avoid_: Proximity group, cluster, room group

**Wake Claim**:
A **Node**'s report that it heard the wake word, carrying its timestamp and signal-to-noise ratio above its local noise floor.
_Avoid_: Wake event, trigger

**Wake Arbitration**:
The time-bounded selection of the single **Node** with the strongest measured speech signal above local noise floor (typically closest to the speaker) within an **Acoustic Group**, issuing a time-bounded lease and cancelling competing **Wake Claims** silently.
_Avoid_: Election, leader selection, deduplication

**Wake Probe**:
A short sample of the wake phrase from the winning **Node**, used only as preliminary speaker evidence for the first command. It is neither a command nor authorization.
_Avoid_: Enrollment, verified speaker

## People, Identity & Access

**Member**:
An enrolled person in the **Household** assigned a **Role** and an isolated personal **Memory Scope**.
_Avoid_: User, profile, account, person

**Member Profile**:
The settings and bindings for one **Member**, including **Role**, speaking preferences, optional account and personal notification destination. An account or phone is not required for membership.
_Avoid_: Voiceprint, device owner

**Role**:
A behavioral and permission category assigned to a **Member** (`adult`, `senior`, `child`) that shapes spoken tone, listening cadence, and allowed actions.
_Avoid_: Tier, group, permission level

**Speaker Identity**:
The resolved provenance of an utterance—either `Identified` (matched to a **Member**), `Ambiguous` (multiple plausible **Members**), or `Unenrolled` (unrecognized voice, which always remains allowed to wake and interact safely).
_Avoid_: Caller, user ID, voice owner

**Guard Policy**:
The declarative Home Assistant visibility and actuation rules for a **Household** that enforce fail-closed entity exposure, denied domains and entities, required service parameters, approved custom scripts, and **Role** restrictions.
_Avoid_: Allowlist, ACL, safety rules

**NodeLink**:
The authenticated local-network WebSocket link between a **Node** and the hub carrying wake arbitration, speech audio, deterministic follow-ups, and proactive **Announcements**.
_Avoid_: Bridge, Assist pipeline


## Conversation, Memory & Proactivity

**Turn**:
One voice exchange on a winning **Node**, from post-wake speech capture through tool execution to spoken reply and optional follow-up listening.
_Avoid_: Request, round, interaction

**Placeholder**:
A brief, context-matched spoken bridge played immediately when a **Turn** invokes a slow operation so the speaker hears no dead air.
_Avoid_: Filler, loading message, ack

**Memory Scope**:
The visibility and retention boundary of stored knowledge: **Room** (local space state), **Household** (shared across all **Nodes**), **Member** (private to one **Member** when permitted by room privacy), or **Session** (sliding short-term window for continuous dialogue and cross-**Room** handoff).
_Avoid_: Layer, bucket, namespace

**Schedule**:
A persisted timer, recurring reminder, or Home Assistant event-triggered rule that fires an **Announcement**.
_Avoid_: Alarm, cron job, task

**Announcement**:
A proactive spoken message routed to specific **Nodes**, **Rooms**, the whole **Household**, or a **Member**'s verified location, subject to quiet hours and privacy rules.
_Avoid_: Broadcast, alert, notification

## Data & Wake-Word Lifecycle

**Collector Artifact**:
An opt-in diagnostic bundle captured from a **Node** or **Turn**—pre-wake audio, command audio, and structured trace metadata—used for wake-word evaluation or **Member** enrollment.
_Avoid_: Recording, clip, log

**Wake-Word Recipe**:
A declarative specification of target phrase, speaker personas, hard-negative confusables, and hardware-in-the-loop evaluation parameters used to train and calibrate a local wake-word model.
_Avoid_: Training config, dataset spec

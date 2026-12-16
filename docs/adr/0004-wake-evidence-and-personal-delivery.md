# 0004: Separate wake detection from speaker authority and personal delivery

A shared microphone can hear a wake phrase from one person and a command from another. The Node decides **whether to listen**, never who may act. The hub verifies the **current command** before loading a Member's context or granting permissions. A personal reminder binds its creator and recipient when created, not when it fires.

## Decisions

- Use a shared streaming acoustic backbone with independent scores for the general phrase, child-like phrase variants and confusable audio. Learn from adult examples as well as children. A child score can lengthen listening but cannot confer a Role. Keep the scalar detector as the deployment baseline; a shadow candidate must not initiate interactions.
- After Wake Arbitration, a consenting winner can send a short **Wake Probe** to the hub over its authenticated connection. It is ephemeral, separate from recognition audio and independent of recording uploads. A wake-only acknowledgement may precede the first command. In paired mode only matching, verified wake and command evidence can start a personal session. Subsequent commands require fresh verification. A different speaker cannot finish another Member's instruction. Require a new complete request without revealing the previous one.
- Keep enrollment separate from wake training. Use locally computed, model-versioned voiceprints with a minimum similarity and separation from the runner-up. No roster labels in the wake model, automatic enrollment, identity by room, or elevation by verbal self-claim. Allow unknown speakers to wake and converse with the restrictive policy. Voice similarity is not replay-resistant authentication; do not relax high-risk controls.
- An authenticated HA account or a verified voice selects a **Member Profile**. Apply Room privacy and Guard Policy independently. Never carry a guest's earlier conversation across fresh wakes by timing alone. A child can have a profile without an HA login or a phone.
- Route personal reminders directly to the bound Member's phone. Local timers, explicit room announcements, home arrival and authorized household announcements are distinct requests. A missing destination is not permission to broadcast, use another phone or trust a model-supplied service name.

## Rejected alternatives

A closed-set speaker classifier on each Node forces retraining when the roster changes and guesses among known people for strangers. Two always-on full detectors duplicate inference. A single household reminder queue or a nearest-room fallback for personal messages can disclose information even if speaker recognition was correct.

## Acceptance and custody

Test clean and noisy adult and child recall separately, confusable and continuous-background false accepts, unknown-speaker rejection, speaker handoff, cancellation, revocation and actual recipient isolation. Freeze the model and thresholds before testing on new independent sources. Report missing coverage rather than counting augmentations as independent people. Bench-test timing, memory, dropped frames, shadow behavior and rollback before activating a candidate.

Public Git contains code, protocols, synthetic fixtures and neutral examples. A private deployment repository may contain its own non-secret configuration and runbooks. Neither repository stores audio, voiceprints, private inference traces, model weights, device images, tokens, certificates with household identities or runtime databases. Keep those in access-controlled storage outside the public checkout, with a retention policy; Git ignore rules are a backstop, not an access boundary.

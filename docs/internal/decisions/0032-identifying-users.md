# 0032. Let one plugin own each identifier, and store it only once confirmed

- **Status:** Proposed
- **Date:** 2026-12-26. Each decision was made earlier, when its component was built.
- **Affects:** `plugins/emailpassword`, `plugins/username`, `plugins/phonenumber`, `plugins/emailverification`, `models`, `store`

## Context and problem

A user is found by an email address, a username, or a phone number. Each has its own form, its own rules, and its own proof that it belongs to the user. Several plugins read them, and the application can write them too.

This record holds the decisions about who owns the rules of an identifier, what is stored, and how an owner gets an address back after a change. The page of each plugin describes the result.

## Decision drivers

In priority order:

1. A reader of a column can trust what it holds.
2. The rules hold for every writer, not only for the plugin's route.
3. A taken-over account can be won back.
4. Unique and normalized values work the same on every database.

## Decisions

### The email and password rules belong to the plugin

**Context:** Sign-up read `AuthContext.Validator` and `AuthContext.PasswordOptions`. `Boot` set neither and `BootConfig` had no field for them, so a booted application panicked on the first sign-up. Only this plugin read them.

**Options considered:**

- *Wire both through `BootConfig`, with a default validator in core.* Every plugin can read one shared policy. An application without passwords (OAuth or magic links only) still carries a password policy, and core gains a `Validator` interface with one consumer.
- *Make them options of the plugin: `emailpassword.New(Options)`.* The dependency is visible where it is used, the zero value has defaults, and `AuthContext` loses two fields. A second plugin that sets passwords can't read the policy from the `AuthContext`.

**Decision:** Chosen - make them options of the plugin: `emailpassword.New(Options)`. `core.Validator`, `core.PasswordOptions`, and the two `AuthContext` fields are removed. The hasher was never a policy choice of the plugin: it comes from `AuthContext.Crypto.Passwords`, which `Boot` builds from `BootConfig.Crypto`. The default email check is `utils.IsValidEmail`, a plain function other plugins can call. Plugins that set passwords are expected to depend on this one and go through it.

**Revisit if:** plugins that don't depend on `emailpassword` need to set passwords. A shared policy on `AuthContext` would then be justified.

### Sign-in takes a struct with an `Extra` map

**Context:** Sign-up took a `behemoth.M`, so a field a plugin adds to the request (an invite code) reached `auth.signUp.before`. Sign-in decoded the body into a two-field struct, so a captcha token or a device id was gone before the before chain ran. A handler could not read it from `hctx.Request` either, since the body had been consumed, and a caller of `Plugin.SignIn` had no way to pass it.

**Options considered:**

- *Take a `behemoth.M`, like sign-up.* One convention and the least code. `SignIn(ctx, behemoth.M{"emial": ...})` compiles, the two required values are checked at run time only, and the exported signature changes.
- *Add `Extra behemoth.M` and keep the JSON round trip.* Small. Handlers get `payload["extra"]["captchaToken"]` on sign-in and `payload["inviteCode"]` on sign-up, so one captcha handler for both points needs two lookups.
- *Add `Extra` and implement `behemoth.Serializable`.* The required input stays typed, the payload is flat, and `Plugin.SignIn` keeps its signature. It costs two methods and a rule for a key that collides with a field.

**Decision:** Chosen - add `Extra` and implement `behemoth.Serializable`. A fixed shape checked by the compiler is preferred over a map, and sign-in's shape is fixed: two required values and an open tail. Sign-up kept its map at first; see the next decision. Other plugins with a flow of fixed input are expected to follow the same shape: a struct for what the flow reads, an `Extra` map for what only handlers read, and `ToMap`/`FromMap` that keep the payload flat.

**Revisit if:** several plugins repeat the same two methods. A helper in `core` that flattens a struct with an `Extra` field would then be worth having.

### Sign-up takes a struct with an `Extra` map

**Context:** `SignUp(ctx, behemoth.M{"emial": ...})` compiled, and failed at run time. An `email` that was not a string was refused only after the before chain had run and the attempt was counted. The flow reads the email, the password, and three profile fields, so its input has a fixed shape too.

**Options considered:**

- *Keep the `behemoth.M`.* No caller changes. Sign-up and sign-in keep two conventions, and the compiler can't find a misspelled key.
- *A `SignUpRequest` with those five fields and `Extra`.* It has the shape of sign-in's credentials. Every call from code changes.

**Decision:** Chosen - a `SignUpRequest` with those five fields and `Extra`. The change costs callers less before v1 than after it. The payload stays flat, and these rules keep existing clients and handlers working:

- A profile field that is not a string is ignored, because the route always signed such a client up.
- `ToMap` leaves out an empty profile field, so a handler can still test for the key.
- `signUpBody` refuses a missing email after the before chain, so a handler can fill it in.

**Revisit if:** a plugin signs up users who have no email.

### The username column belongs to the plugin, not to core

**Context:** `users.username` was a core column: nullable, not unique, written by sign-up as the client sent it. An empty one was stored as `""`. Signing in by it needs it unique and normalized.

**Options considered:**

- *A unique index on the core column.* One column. `User.ToMap` writes an empty string for an empty field, so a unique index would allow one user without a username; core would have to write `NULL` for this one field. The typed casing would be lost, and every application would keep a column that only this plugin gives a meaning.
- *Keep the core column for display and add a unique lookup column.* No change to core, and the casing is kept. Two columns have to stay in step, and the core one still has no rules without the plugin.
- *Remove the column from core and let the plugin contribute it.* One column with one owner. A contributed column that is not set is left out of the insert, so "no username" is `NULL` without special handling. It changes `models.User`, which no application depended on yet.

**Decision:** Chosen - remove the column from core and let the plugin contribute it. `models.User` lost `Username`, `GetUsername`, and `UserUsername`, sign-up stopped copying the field, and `FromUserInfo` (removed later with the OAuth provider code) stopped setting it to the email.

**Revisit if:** core needs a username without the email/password plugin, for a sign-in plugin that has no passwords.

### A username is stored in lowercase, with the typed form in a second column

**Context:** Users expect `Ada` and `ada` to be the same account, and some expect to see `Ada`.

**Options considered:**

- *Store as typed and compare case-insensitively.* Needs a case-insensitive unique index, which each database and MongoDB do differently.
- *Store the lowercase form only.* A plain unique constraint works everywhere. The typed form is lost.
- *Two columns: the lowercase form and the typed one.* Both needs are met, at the cost of a second column on every user.

**Decision:** Chosen - two columns. `username` holds the lowercase form and is unique, and `display_username` holds the form the user typed. The plugin first stored the lowercase form alone, and the second column was added next to it without changing it ([`username.md`](../plugins/username.md#the-display-username-spells-the-username)).

### `phone_number` holds confirmed numbers only

**Context:** A number can be stored when the user types it and flagged once confirmed, or stored only once confirmed.

**Options considered:**

- *`phone_number` plus `phone_number_verified`.* A profile can show a pending number. Every reader has to check the flag, the unique column can be squatted with a number that was never confirmed, and sign-in has to refuse unverified numbers.
- *Write the number at the confirmation.* One column. The pending number lives in the code's metadata for five minutes and is gone if it is not confirmed.

**Decision:** Chosen - write the number at the confirmation. The email change flow made the same choice for a new address.

**Revisit if:** sign-up by phone is built and has to hold a number before any code is confirmed.

### A direct write of a phone number is refused

**Context:** With the previous decision, a `Store.UpdateUser` that sets `phone_number` would put an unconfirmed number into a column every reader trusts.

**Options considered:**

- *Document that the flow has to be used.* Nothing to build. An application's profile update route breaks the rule without anyone noticing.
- *Refuse in the data handlers unless the write comes from the plugin.* The rule holds for every writer. The application needs a way to vouch for a number, and the handlers need to recognize the plugin's own writes.

**Decision:** Chosen - refuse in the data handlers unless the write comes from the plugin, with the note in `Values` as the recognition and `SetPhoneNumber` as the way in for the application. Removing a number is allowed directly: it grants nothing.

### An email change sends a revert link to the old address at the request

**Context:** The old address has to be able to stop a change it did not ask for.

**Options considered:**

- *A notice without a link.* The owner learns of it and can do nothing.
- *A cancel link that works until the confirm.* Someone who took over a session confirms from their own mailbox within seconds, so the link is nearly always too late.
- *Approval from the old address before the change.* The strongest. A user who lost the old mailbox, which is a common reason to change, can't change at all.
- *A link that works before and after the confirm, for some days.* It drops a pending change and undoes an applied one. The old mailbox keeps a say over the account for that long.

**Decision:** Chosen - a link that works before and after the confirm, for some days, sent when the change is requested and not when it is applied, so the owner hears of an attempt as early as possible. `RevertTTL` is 72 hours by default.

**Revisit if:** the window proves too long for users who change address because the old mailbox is compromised. A shorter default, or an option to send the notice without a link, would cover that.

### The older revert link wins

**Context:** After two changes, `a@` to `b@` to `c@`, two revert links exist: one at `a@` that restores `a@`, one at `b@` that restores `b@`. If someone took the account over at the first change, `b@` is theirs.

**Options considered:**

- *A new request revokes the earlier revert links.* One live link per user, as for the other tokens. Whoever took the account over makes a second request and the owner's link is dead.
- *Using a revert link revokes all the others.* The holder of `b@` uses their link first and kills the owner's.
- *Links never affect each other.* The owner restores `a@`, and the holder of `b@` then uses their link to put `b@` back.
- *Using a link revokes the links issued after it.* A link can cancel later ones and never earlier ones.

**Decision:** Chosen - using a link revokes the links issued after it. The address that held the account earliest has the last word, in whatever order the links are used. It needs to revoke a subset of a subject's tokens, which is what `ListForSubject` was added for. The comparison is "not created before" and not "created after", because some databases store the creation time to the second.

A used link is revoked too, since its revert may still be running. [`emailverification.md`](../plugins/emailverification.md#writes-are-guarded-on-the-address-that-was-read) explains why that is enough for the older link to win when the two reverts run at the same time.

### The old address is reserved while its link works

**Context:** After a change from `a@` to `b@`, the revert link at `a@` puts `a@` back. If another account takes `a@` first, the revert can't. Someone who took an account over could sign up with `a@` on purpose; that needs no access to its mailbox.

**Options considered:**

- *Nothing.* The revert answers `email_taken`, and the owner goes to support.
- *At the revert, take the address from an account that never verified it*, and give that account a placeholder address. A sign-up with the address can only be unverified, since its mailbox is the owner's. The other account was given the address and loses it later, which is unfair to someone who signed up with it by mistake while verification is off.
- *Reserve the address while the link works*, and refuse it to every other account from the data handlers. The other account is refused at the start, before it has built anything on the address. Someone with a real claim to the address waits up to `RevertTTL`.

**Decision:** Chosen - reserve it, in a core table generic over the column (`column_name`, `column_value`), so that the username plugin can keep released usernames the same way. The reservation lasts as long as the link that can restore the address: it is written with the link's expiry and released when the revert puts the address back, or revokes the link. The data handlers refuse a reserved address with the same conflict as a taken one, so sign-up, OAuth, a confirm and a direct write all answer `email_taken` without knowing about reservations.

The handlers are registered only with the change flow on, so an application that does not use it never reads the table. `Store.DeleteUser` does delete from it for every user, which makes the migration a requirement for every application, as for `verification_codes`.

**Revisit if:** an address the account never verified should not be reserved, or applications want to release an address early.

## Consequences

Gains:

- The compiler checks the required input of a sign-up and a sign-in.
- A phone number in the column is always a confirmed one.
- The first owner of an address has the last word over an email change.

Costs and risks:

- An application sets a phone number through `SetPhoneNumber` and not through the store.
- An old address can't be used by another account for up to `RevertTTL` after a change.
- The old mailbox keeps a say over the account for that long.
- Every application needs the table of reserved values.

## Invariants

- `phone_number` holds confirmed numbers only. A sign-in by code trusts the column.
- `username` holds the lowercase form. The unique constraint compares stored values, so another form would let two users share a name.
- Using a revert link revokes only the links issued after it. Otherwise whoever took the account over could cancel the link of the owner.

## References

- [ADR-0033](0033-sending-links-and-codes.md): how the links and codes are sent
- [`emailpassword.md`](../plugins/emailpassword.md), [`username.md`](../plugins/username.md), [`phonenumber.md`](../plugins/phonenumber.md), and [`emailverification.md`](../plugins/emailverification.md)

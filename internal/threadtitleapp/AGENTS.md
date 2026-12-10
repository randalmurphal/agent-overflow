# internal/threadtitleapp/

Application coordination for automatic and user-triggered thread-title generation.

The service owns the per-thread in-flight claim, auto/heal/regeneration policy,
prompt/context and image-path gathering, result sanitization, and the
compare-and-swap persistence. Image paths are selected on
`store.Attachment.Kind`, never on a `image/` MIME prefix: `image/heic` is
a `file` because no provider ingests one, and a pre-v75 row's empty kind
is an image.

With `IssueKeyTitles` on, a key repeated in the first
`threadtitle.IssueKeyMessages` user messages heads the title. A later send
may re-title only a thread whose title this service set in this process, so a
user rename is never replaced.

`main` injects the provider generator and projects the two callbacks onto
Wails events and Claude peer-session naming.

The generator is the only process-capable boundary. Package tests must inject a
fake and must never resolve or spawn a provider binary.

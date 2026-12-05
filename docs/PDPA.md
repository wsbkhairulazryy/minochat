# Personal data (PDPA)

How MinoChat supports Malaysia's Personal Data Protection Act 2010. This is
a summary of the tools, not legal advice: check your obligations with
someone qualified, especially after the 2024 amendments.

| PDPA principle | In MinoChat |
|---|---|
| **Notice and choice** | Settings → Privacy: a link to your privacy notice appears under the website chat. The chat says when an AI assistant answers. Write your notice to cover chat, WhatsApp, the AI assistant (Google Gemini) and how long you keep data. |
| **Disclosure** | Customer data goes to Google (Gemini) only when the AI assistant, routing, summaries or suggested replies are used; to Meta for WhatsApp; to your email provider for staff emails. On Gemini's free tier Google may use prompts to improve its products: use the paid tier for real customers. |
| **Security** | HTTPS everywhere, two-step login for every user, roles and permissions, encrypted integration keys and 2FA secrets, rate limits, an audit log, and protections against common web attacks (CSRF, XSS, clickjacking). |
| **Retention** | Settings → Privacy: closed conversations (and their attachments) older than the period you choose are deleted nightly, then customers left with no conversations, then closed tickets. Recorded in the audit log. |
| **Data integrity** | Agents can correct a customer's name and email (Contacts, or beside a conversation). |
| **Access** | Contacts → the customer → **Download their data**: a JSON file with their details, conversations, messages, ratings and tickets. Recorded in the audit log. |
| **Correction / withdrawal** | Contacts → the customer → **Delete their data** (type DELETE): removes their details, conversations, messages, attachments and ratings. Their tickets stay for reports without their details or comments. The audit log keeps only that it happened, not who they were. |

Notes

- Backups still hold deleted data until they age out (14 days, Sunday
  backups 8 weeks). Say so in your notice, or shorten `BACKUP_KEEP_*`.
- Only admins see the download and delete tools and the Privacy settings.
- Agents see every conversation (decision: everyone sees everything);
  narrow this later with teams if needed.

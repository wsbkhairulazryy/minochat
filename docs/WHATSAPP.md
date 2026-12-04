# Connecting a real WhatsApp number

MinoChat uses Meta's **WhatsApp Business Cloud API**. You can start with
Meta's free test number, which needs no business verification.

## 1. Create the Meta app (about 15 minutes)

1. Go to https://developers.facebook.com, log in, and choose
   **My Apps → Create app**. Pick the **Business** type.
2. In the app, add the **WhatsApp** product. Meta creates a test business
   account and a **test phone number**.
3. Open **WhatsApp → API Setup** and note:
   - **Phone number ID**
   - **WhatsApp Business Account ID**
   - the **temporary access token** (lasts 24 hours; see step 5 for a permanent one)
4. Under **To**, add up to five phone numbers that may receive test messages,
   and confirm each with the code WhatsApp sends.
5. Open **App settings → Basic** and copy the **App secret**.

## 2. Make MinoChat reachable from the internet

Meta must reach the webhook over HTTPS.

- **On a server:** set `BASE_URL` to its public https address.
- **On your computer, for testing:** run a tunnel, for example
  `cloudflared tunnel --url http://localhost:8080`, and set `BASE_URL` to the
  https address it prints. Restart MinoChat after changing `BASE_URL`.

## 3. Connect it in MinoChat

1. **Settings → Integrations → Connect WhatsApp.**
2. Paste the Phone number ID, Business Account ID, access token and App
   secret. Leave the API address as `https://graph.facebook.com`; set the
   Graph API version to the one shown in your Meta app.
3. Save. MinoChat tests the connection straight away.
4. Copy the **Callback URL** and **Verify token** shown on the page.

## 4. Point Meta's webhook at MinoChat

1. In the Meta app, open **WhatsApp → Configuration → Webhook → Edit**.
2. Paste the Callback URL and Verify token, then **Verify and save**.
3. Under **Webhook fields**, subscribe to **messages**.

Send a WhatsApp message from one of your test phones to the test number: it
appears in the inbox. Replies go back to the phone, with delivered and read
ticks.

## 5. Before going live

- **Permanent token:** in Meta Business Settings, create a **system user**,
  give it access to the app and the WhatsApp account, and generate a token
  with `whatsapp_business_messaging` and `whatsapp_business_management`.
  Paste it in MinoChat (the old one is replaced; the rest is kept).
- **Business verification** and your own phone number: required for real
  customers, higher sending limits and your company name in WhatsApp.
- **Templates:** create message templates in WhatsApp Manager. Meta reviews
  them, usually within a day. Approved ones appear in MinoChat's template form.
- **Allowed websites** and other go-live items: see the README's production checklist.

## Troubleshooting

| What you see | Likely cause |
|---|---|
| "Invalid OAuth access token" (code 190) | The token expired (test tokens last 24 hours) or was pasted incompletely |
| Meta says the callback URL couldn't be verified | `BASE_URL` isn't public HTTPS, or the verify token doesn't match |
| Messages from customers don't arrive | Not subscribed to the **messages** webhook field, or the connection is turned off |
| "Re-engagement message" (code 131047) | More than 24 hours since the customer wrote; send a template |
| "Recipient phone number not in allowed list" (code 131030) | With the test number, add the recipient under **To** in API Setup |

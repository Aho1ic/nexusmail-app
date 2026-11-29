// Consent to send mail to the deployment's translation endpoint, kept per
// browser and per endpoint: the stored value is the endpoint_id the user agreed
// to, so a changed NEXUSMAIL_TRANSLATE_URL needs a new agreement before anything
// is sent there. Declining stores nothing, so the next attempt asks again.
const consentKey = 'nexusmail.translate-consent'

export function translateConsentFor(endpointID: string | undefined): boolean {
  if (!endpointID) return false
  try { return localStorage.getItem(consentKey) === endpointID } catch { return false }
}

export function grantTranslateConsent(endpointID: string) {
  try { localStorage.setItem(consentKey, endpointID) } catch { /* consent then lasts for this attempt only */ }
}

export function revokeTranslateConsent() {
  try { localStorage.removeItem(consentKey) } catch { /* nothing stored */ }
}

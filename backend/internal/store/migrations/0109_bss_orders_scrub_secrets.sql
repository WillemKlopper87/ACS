-- An order kept its writes, a plain wifi_password's passphrase included,
-- for ever. From now on the secret values are dropped when an order is
-- dispatched or dead-lettered (bss.redactedParameters); only a
-- PENDING_DISPATCH order is sent again from its stored writes, so it keeps
-- them. This applies the same rule to orders that ended before: the value of
-- every write to a secret path (one containing password, passphrase,
-- presharedkey or secret, as bss.isSecretPath decides) becomes the redaction
-- placeholder. Reconciliation already reports such paths as unverifiable
-- and never shows their value, so nothing reads the values that go.
UPDATE bss_orders
   SET parameters = (
       SELECT COALESCE(jsonb_agg(CASE
           WHEN COALESCE(w->>'value', '') <> ''
            AND EXISTS (SELECT 1 FROM unnest(ARRAY['password', 'passphrase', 'presharedkey', 'secret']) AS m(marker)
                         WHERE strpos(lower(COALESCE(w->>'name', '')), m.marker) > 0)
           THEN jsonb_set(w, '{value}', to_jsonb('***REDACTED***'::text))
           ELSE w END ORDER BY n), '[]'::jsonb)
       FROM jsonb_array_elements(parameters) WITH ORDINALITY AS e(w, n))
 WHERE status IN ('DISPATCHED', 'DEAD_LETTERED')
   AND jsonb_typeof(parameters) = 'array';

<?php
// Copy to a path OUTSIDE public_html (for example /home/USER/otp-config.php),
// fill in the real values, and define OTP_CONFIG_PATH in the form to point at it.
return [
    'base_url' => 'https://otp.example.invalid',
    'cf_client_id' => 'REPLACE_WITH_CF_ACCESS_CLIENT_ID',
    'cf_client_secret' => 'REPLACE_WITH_CF_ACCESS_CLIENT_SECRET',
    'signing_secret' => 'REPLACE_WITH_OTP_SIGNING_SECRET_AT_LEAST_32_BYTES',
];

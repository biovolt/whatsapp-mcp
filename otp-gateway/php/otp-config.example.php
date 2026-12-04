<?php
// Copy to a path OUTSIDE public_html (for example /home/USER/otp-config.php),
// fill in the real values, and define OTP_CONFIG_PATH in the form to point at it.
// otp-client.php sends nothing while a secret is empty or still a placeholder.
return [
    'base_url' => 'https://otp.example.invalid',
    'cf_client_id' => '',
    'cf_client_secret' => '',
    'signing_secret' => '',
];

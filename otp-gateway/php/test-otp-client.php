<?php
// CLI-only test for otp-client.php. Not uploaded to the server.
// Usage: php test-otp-client.php

$failures = 0;
function check($name, $ok)
{
    global $failures;
    echo ($ok ? 'PASS ' : 'FAIL ') . $name . "\n";
    if (!$ok) {
        $failures++;
    }
}

// Config pointing at a closed port so network calls fail fast.
$cfg = sys_get_temp_dir() . '/otp-test-config-' . getmypid() . '.php';
file_put_contents($cfg, "<?php return ['base_url'=>'http://127.0.0.1:1','cf_client_id'=>'id','cf_client_secret'=>'secret','signing_secret'=>'test-secret-0123456789abcdef0123456789'];");
define('OTP_CONFIG_PATH', $cfg);

require __DIR__ . '/otp-client.php';

$sig = otp_sign(
    'test-secret-0123456789abcdef0123456789',
    '1700000000',
    'n0nce123',
    'POST',
    '/v1/otp/send',
    '{"phone":"0821234567","client_ip":"203.0.113.7"}'
);
check('otp_sign matches the shared test vector', $sig === '7e88a2ae70799e4eeb9b99b511751f30677680b0ab269581d3aee3a03b44d1ea');

$_SERVER['REMOTE_ADDR'] = '203.0.113.7';
check('otp_send returns unavailable when the gateway is unreachable', otp_send('0821234567') === ['ok' => false, 'error' => 'unavailable']);
check('otp_verify returns false when the gateway is unreachable', otp_verify('abc', '123456') === false);

unlink($cfg);
exit($failures === 0 ? 0 : 1);

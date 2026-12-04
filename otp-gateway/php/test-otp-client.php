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

// Config pointing at a closed port so network calls fail fast. Cases rewrite it.
$cfg = sys_get_temp_dir() . '/otp-test-config-' . getmypid() . '.php';
$good = ['base_url' => 'http://127.0.0.1:1', 'cf_client_id' => 'id', 'cf_client_secret' => 'secret', 'signing_secret' => 'test-secret-0123456789abcdef0123456789'];
function write_config($cfg, array $c)
{
    file_put_contents($cfg, '<?php return ' . var_export($c, true) . ';');
}
write_config($cfg, $good);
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

// A request counts as made if anything connected to a local listener.
function request_made_with(array $c, $cfg)
{
    $srv = stream_socket_server('tcp://127.0.0.1:0', $errno, $errstr);
    $port = (int) substr(strrchr(stream_socket_get_name($srv, false), ':'), 1);
    $c['base_url'] = str_replace('{port}', (string) $port, $c['base_url']);
    write_config($cfg, $c);
    $r = otp_send('0821234567');
    $v = otp_verify('abc', '123456');
    $conn = @stream_socket_accept($srv, 0);
    fclose($srv);
    return [$r, $v, $conn !== false];
}

$refused = [
    'placeholder signing secret' => ['signing_secret' => 'REPLACE_WITH_OTP_SIGNING_SECRET_AT_LEAST_32_BYTES'],
    'empty signing secret' => ['signing_secret' => ''],
    'placeholder cf secret' => ['cf_client_secret' => 'REPLACE_WITH_CF_ACCESS_CLIENT_SECRET'],
    'empty cf secret' => ['cf_client_secret' => ''],
    'plain http base_url' => ['base_url' => 'http://127.0.0.1.example.invalid:{port}'],
    'plain http localhost base_url' => ['base_url' => 'http://localhost:{port}'],
];
foreach ($refused as $name => $override) {
    $c = array_merge($good, ['base_url' => 'http://127.0.0.1:{port}'], $override);
    list($r, $v, $connected) = request_made_with($c, $cfg);
    check("refused and nothing sent: $name", $r === ['ok' => false, 'error' => 'unavailable'] && $v === false && !$connected);
}

unlink($cfg);
exit($failures === 0 ? 0 : 1);

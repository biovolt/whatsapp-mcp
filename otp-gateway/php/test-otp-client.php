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

// Positive control: a good config must reach a local listener with a correct signed request.
// The listener is a child php process that serves one request and saves it to a file.
function serve_one($reply, $out, $status = 200)
{
    $code = '$s = stream_socket_server("tcp://127.0.0.1:0"); '
        . 'fwrite(STDOUT, substr(strrchr(stream_socket_get_name($s, false), ":"), 1) . "\n"); fflush(STDOUT); '
        . '$c = stream_socket_accept($s, 10); if (!$c) { exit(1); } $raw = ""; '
        . 'while (strpos($raw, "\r\n\r\n") === false) { $raw .= fread($c, 8192); } '
        . 'list($h, $b) = explode("\r\n\r\n", $raw, 2); preg_match("/Content-Length: *(\d+)/i", $h, $m); '
        . 'while (strlen($b) < (int) $m[1]) { $b .= fread($c, 8192); } '
        . 'file_put_contents($argv[1], $h . "\r\n\r\n" . $b); '
        . 'fwrite($c, "HTTP/1.1 " . $argv[3] . " X\r\nContent-Type: application/json\r\nContent-Length: " . strlen($argv[2]) . "\r\nConnection: close\r\n\r\n" . $argv[2]);';
    $proc = proc_open([PHP_BINARY, '-r', $code, $out, $reply, (string) $status], [1 => ['pipe', 'w']], $pipes);
    $port = (int) trim(fgets($pipes[1]));
    return [$proc, $port];
}

function received_request($out)
{
    $raw = is_file($out) ? file_get_contents($out) : '';
    if ($raw === '') {
        return null;
    }
    list($h, $body) = explode("\r\n\r\n", $raw, 2);
    $lines = explode("\r\n", $h);
    $headers = [];
    foreach (array_slice($lines, 1) as $l) {
        list($k, $v) = explode(':', $l, 2);
        $headers[strtolower($k)] = trim($v);
    }
    return [$lines[0], $headers, $body];
}

$good_real = ['cf_client_id' => 'abc123.access', 'cf_client_secret' => 'cf-secret-9f8e7d6c5b4a', 'signing_secret' => 'test-secret-0123456789abcdef0123456789'];
$cases = [
    'otp_send' => ['/v1/otp/send', '{"request_id":"req-1"}', function () { return otp_send('0821234567') === ['ok' => true, 'request_id' => 'req-1']; }],
    'otp_verify' => ['/v1/otp/verify', '{"valid":true}', function () { return otp_verify('req-1', '123456') === true; }],
];
foreach ($cases as $name => $case) {
    list($path, $reply, $call) = $case;
    $out = sys_get_temp_dir() . '/otp-test-request-' . getmypid() . '-' . $name . '.txt';
    @unlink($out);
    list($proc, $port) = serve_one($reply, $out);
    write_config($cfg, array_merge($good_real, ['base_url' => 'http://127.0.0.1:' . $port]));
    $result_ok = $call();
    proc_close($proc);
    $req = received_request($out);
    @unlink($out);
    $ok = $req !== null && $req[0] === 'POST ' . $path . ' HTTP/1.1';
    if ($ok) {
        list(, $hd, $body) = $req;
        foreach (['x-timestamp', 'x-nonce', 'x-signature', 'cf-access-client-id', 'cf-access-client-secret'] as $k) {
            $ok = $ok && isset($hd[$k]) && $hd[$k] !== '';
        }
        $ok = $ok && $hd['cf-access-client-id'] === 'abc123.access' && $hd['cf-access-client-secret'] === 'cf-secret-9f8e7d6c5b4a';
        $ok = $ok && $hd['x-signature'] === otp_sign($good_real['signing_secret'], $hd['x-timestamp'], $hd['x-nonce'], 'POST', $path, $body);
    }
    check("good config sends one signed request and uses the reply: $name", $ok && $result_ok);
}

// A gateway 400 not_on_whatsapp reaches the form unchanged.
$out = sys_get_temp_dir() . '/otp-test-request-' . getmypid() . '-notwa.txt';
list($proc, $port) = serve_one('{"error":"not_on_whatsapp"}', $out, 400);
write_config($cfg, array_merge($good_real, ['base_url' => 'http://127.0.0.1:' . $port]));
$r = otp_send('0821234567');
proc_close($proc);
@unlink($out);
check('otp_send passes a 400 not_on_whatsapp through', $r === ['ok' => false, 'error' => 'not_on_whatsapp']);

// A config file that does not return an array is unusable: no fatal error, nothing sent.
$srv = stream_socket_server('tcp://127.0.0.1:0', $errno, $errstr);
file_put_contents($cfg, '<?php return 1;');
$r = otp_send('0821234567');
$v = otp_verify('abc', '123456');
$conn = @stream_socket_accept($srv, 0);
fclose($srv);
check('non-array config: unavailable, false, nothing sent', $r === ['ok' => false, 'error' => 'unavailable'] && $v === false && $conn === false);

unlink($cfg);
exit($failures === 0 ? 0 : 1);

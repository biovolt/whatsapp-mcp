<?php
// PHP client for the otp-gateway. Works on PHP 7.4 and 8.x with the curl extension.
// The form defines OTP_CONFIG_PATH (outside public_html) before requiring this file.
// See otp-config.example.php for the config format.

function otp_sign($secret, $ts, $nonce, $method, $path, $body)
{
    return hash_hmac('sha256', $ts . "\n" . $nonce . "\n" . $method . "\n" . $path . "\n" . $body, $secret);
}

function otp_config()
{
    return require OTP_CONFIG_PATH;
}

// True only for a real config: https base_url (plain http only to 127.0.0.1 for
// local tests) and secrets that are set and not the example placeholder.
function otp_config_usable($cfg)
{
    if (!is_array($cfg)) {
        return false;
    }
    foreach (['signing_secret', 'cf_client_secret'] as $key) {
        if (!isset($cfg[$key]) || !is_string($cfg[$key]) || $cfg[$key] === '' || strpos($cfg[$key], 'REPLACE') !== false) {
            return false;
        }
    }
    if (!isset($cfg['base_url']) || !is_string($cfg['base_url'])) {
        return false;
    }
    return preg_match('#^https://[^/]#', $cfg['base_url']) === 1
        || preg_match('#^http://127\.0\.0\.1(:[0-9]+)?(/|$)#', $cfg['base_url']) === 1;
}

// POST a signed JSON body to the gateway. Returns [http_status, decoded_json_array],
// or null on a network failure or a reply that is not a JSON object.
function otp_post($path, array $payload)
{
    $cfg = otp_config();
    if (!otp_config_usable($cfg)) {
        return null;
    }
    $body = json_encode($payload);
    $ts = (string) time();
    $nonce = bin2hex(random_bytes(16));
    $signature = otp_sign($cfg['signing_secret'], $ts, $nonce, 'POST', $path, $body);

    $ch = curl_init(rtrim($cfg['base_url'], '/') . $path);
    curl_setopt_array($ch, [
        CURLOPT_POST => true,
        CURLOPT_POSTFIELDS => $body,
        CURLOPT_RETURNTRANSFER => true,
        CURLOPT_TIMEOUT => 20,
        CURLOPT_SSL_VERIFYPEER => true,
        CURLOPT_SSL_VERIFYHOST => 2,
        CURLOPT_HTTPHEADER => [
            'Content-Type: application/json',
            'CF-Access-Client-Id: ' . $cfg['cf_client_id'],
            'CF-Access-Client-Secret: ' . $cfg['cf_client_secret'],
            'X-Timestamp: ' . $ts,
            'X-Nonce: ' . $nonce,
            'X-Signature: ' . $signature,
        ],
    ]);
    $raw = curl_exec($ch);
    $status = (int) curl_getinfo($ch, CURLINFO_HTTP_CODE);
    curl_close($ch);

    if ($raw === false) {
        return null;
    }
    $data = json_decode($raw, true);
    if (!is_array($data)) {
        return null;
    }
    return [$status, $data];
}

function otp_client_ip()
{
    return isset($_SERVER['REMOTE_ADDR']) ? (string) $_SERVER['REMOTE_ADDR'] : '';
}

// Returns ['ok'=>true,'request_id'=>...] or ['ok'=>false,'error'=>..., 'retry_after'=>?int].
function otp_send($phone)
{
    $unavailable = ['ok' => false, 'error' => 'unavailable'];
    $res = otp_post('/v1/otp/send', ['phone' => $phone, 'client_ip' => otp_client_ip()]);
    if ($res === null) {
        return $unavailable;
    }
    list($status, $data) = $res;

    if ($status === 200 && isset($data['request_id']) && is_string($data['request_id'])) {
        return ['ok' => true, 'request_id' => $data['request_id']];
    }
    if (in_array($status, [400, 401, 413, 429, 500, 502], true) && isset($data['error']) && is_string($data['error'])) {
        $out = ['ok' => false, 'error' => $data['error']];
        if ($status === 429 && isset($data['retry_after']) && is_int($data['retry_after'])) {
            $out['retry_after'] = $data['retry_after'];
        }
        return $out;
    }
    return $unavailable;
}

function otp_verify($requestId, $code)
{
    $res = otp_post('/v1/otp/verify', [
        'request_id' => $requestId,
        'code' => $code,
        'client_ip' => otp_client_ip(),
    ]);
    if ($res === null) {
        return false;
    }
    list($status, $data) = $res;
    return $status === 200 && isset($data['valid']) && $data['valid'] === true;
}

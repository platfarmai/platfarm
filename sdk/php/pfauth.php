<?php
/**
 * Platfarm PHP 验签唯一实现。模板 require 本文件，不要再复制 JWT 解析。
 */

const PF_ISSUER = 'pf-auth';

function pf_b64url_decode(string $s): string|false
{
    $b64 = strtr($s, '-_', '+/');
    $rem = strlen($b64) % 4;
    if ($rem > 0) {
        $b64 .= str_repeat('=', 4 - $rem);
    }
    return base64_decode($b64, true);
}

function pf_pub_for(string $token): mixed
{
    $parts = explode('.', $token);
    $rawHeader = pf_b64url_decode($parts[0] ?? '');
    $header = $rawHeader !== false ? json_decode($rawHeader, true) : null;
    $kid = is_array($header) && is_string($header['kid'] ?? null) ? $header['kid'] : '';
    $dir = getenv('JWT_EXTRA_PUB_DIR') ?: '';
    if ($kid !== '' && $dir !== '' && preg_match('/^[a-zA-Z0-9_-]{1,64}$/', $kid) === 1) {
        $extra = rtrim($dir, '/\\') . DIRECTORY_SEPARATOR . $kid . '.pub';
        if (is_file($extra)) {
            return openssl_pkey_get_public(file_get_contents($extra));
        }
    }
    $path = getenv('JWT_PUBLIC_KEY_FILE') ?: '/pf/jwt.pub';
    return openssl_pkey_get_public(file_get_contents($path));
}

function pf_verify(string $token): array
{
    $parts = explode('.', $token);
    if (count($parts) !== 3) {
        throw new RuntimeException('malformed token');
    }
    [$h, $p, $sig] = $parts;
    $rawSig = pf_b64url_decode($sig);
    $rawPayload = pf_b64url_decode($p);
    if ($rawSig === false || $rawPayload === false) {
        throw new RuntimeException('malformed base64url segment');
    }
    $pub = pf_pub_for($token);
    if ($pub === false || openssl_verify("$h.$p", $rawSig, $pub, OPENSSL_ALGO_SHA256) !== 1) {
        throw new RuntimeException('invalid signature');
    }
    $claims = json_decode($rawPayload, true);
    if (!is_array($claims) || ($claims['iss'] ?? '') !== PF_ISSUER) {
        throw new RuntimeException('invalid issuer');
    }
    if (($claims['exp'] ?? 0) < time()) {
        throw new RuntimeException('token expired');
    }
    return $claims;
}

function pf_identity(array $headers): array
{
    $auth = $headers['Authorization'] ?? $headers['authorization'] ?? '';
    if (!str_starts_with($auth, 'Bearer ')) {
        throw new RuntimeException('missing bearer token');
    }
    $claims = pf_verify(trim(substr($auth, 7)));
    $type = $claims['tokenType'] ?? '';
    if ($type === 'access') {
        return $claims;
    }
    if ($type === 'service') {
        $accept = array_filter(array_map('trim', explode(',', getenv('PF_ACCEPT_SERVICE_TOKENS') ?: '')), static fn(string $v): bool => $v !== '');
        if (!in_array($claims['svc'] ?? '', $accept, true) && !in_array('*', $accept, true)) {
            throw new RuntimeException('service caller not allowed');
        }
        $userTok = trim($headers['X-PF-User-Token'] ?? $headers['x-pf-user-token'] ?? '');
        if (stripos($userTok, 'Bearer ') === 0) {
            $userTok = trim(substr($userTok, 7));
        }
        if ($userTok !== '') {
            $user = pf_verify($userTok);
            if (($user['tokenType'] ?? '') !== 'access') {
                throw new RuntimeException('X-PF-User-Token must be an access token');
            }
            return $user;
        }
        return $claims;
    }
    throw new RuntimeException('access or service token required');
}

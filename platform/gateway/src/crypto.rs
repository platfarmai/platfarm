use aes_gcm::aead::{Aead, KeyInit};
use aes_gcm::{Aes256Gcm, Nonce};
use base64::engine::general_purpose::STANDARD as B64;
use base64::Engine;
use hkdf::Hkdf;
use rand::RngCore;
use serde::Serialize;
use sha2::Sha256;

#[derive(Serialize)]
struct EncryptedEnvelope<'a> {
    v: u8,
    alg: &'static str,
    kid: &'a str,
    iv: String,
    ct: String,
}

/// Wire-compatible with Kong `cryptoBodyLua`:
/// - HKDF-SHA256: salt = `token_id`, ikm = `secret`, info = `"pf-data"`, outlen = 32
/// - AES-256-GCM: random 12-byte IV, `ct` = base64(ciphertext || 16-byte AEAD tag)
pub fn encrypt_response_body(secret: &str, token_id: &str, plaintext: &[u8]) -> Result<Vec<u8>, String> {
    let hk = Hkdf::<Sha256>::new(Some(token_id.as_bytes()), secret.as_bytes());
    let mut key = [0u8; 32];
    hk.expand(b"pf-data", &mut key)
        .map_err(|_| "hkdf expand failed".to_string())?;

    let mut iv = [0u8; 12];
    rand::thread_rng().fill_bytes(&mut iv);

    let cipher = Aes256Gcm::new_from_slice(&key).map_err(|_| "cipher init failed".to_string())?;
    let ct_with_tag = cipher
        .encrypt(Nonce::from_slice(&iv), plaintext)
        .map_err(|_| "aes-256-gcm encrypt failed".to_string())?;

    let env = EncryptedEnvelope {
        v: 1,
        alg: "A256GCM",
        kid: token_id,
        iv: B64.encode(iv),
        ct: B64.encode(ct_with_tag),
    };

    serde_json::to_vec(&env).map_err(|e| format!("encode envelope: {e}"))
}

pub fn should_exempt_path(path: &str, exempt_paths: &[String]) -> bool {
    exempt_paths
        .iter()
        .any(|e| !e.is_empty() && (path == e || path.ends_with(e)))
}

#[cfg(test)]
mod tests {
    use super::*;
    use aes_gcm::aead::Aead;

    #[test]
    fn roundtrip_hkdf_aes256gcm() {
        let secret = "super-secret-data-key";
        let kid = "tok_123456";
        let plain = br#"{"hello":"world","amount":42}"#;
        let out = encrypt_response_body(secret, kid, plain).unwrap();
        let v: serde_json::Value = serde_json::from_slice(&out).unwrap();
        assert_eq!(v["v"], 1);
        assert_eq!(v["alg"], "A256GCM");
        assert_eq!(v["kid"], kid);

        let iv = B64.decode(v["iv"].as_str().unwrap()).unwrap();
        let ct = B64.decode(v["ct"].as_str().unwrap()).unwrap();
        let hk = Hkdf::<Sha256>::new(Some(kid.as_bytes()), secret.as_bytes());
        let mut key = [0u8; 32];
        hk.expand(b"pf-data", &mut key).unwrap();
        let dec = Aes256Gcm::new_from_slice(&key)
            .unwrap()
            .decrypt(Nonce::from_slice(&iv), ct.as_slice())
            .unwrap();
        assert_eq!(dec, plain);
    }
}

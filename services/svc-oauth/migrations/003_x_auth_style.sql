-- 003_x_auth_style.sql: heal builtin X (Twitter) OAuth 2.0 preset to confidential client HTTP Basic auth.

UPDATE oauth_providers
   SET auth_style = 'basic'
 WHERE driver = 'x'
   AND auth_url = ''
   AND token_url = ''
   AND auth_style = 'post';

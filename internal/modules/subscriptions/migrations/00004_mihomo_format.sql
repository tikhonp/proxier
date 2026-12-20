-- +goose Up
UPDATE subs_subscriptions
SET formats = 'uri-plain,uri-base64,mihomo'
WHERE formats = 'uri-plain,uri-base64';

-- +goose Down
UPDATE subs_subscriptions
SET formats = 'uri-plain,uri-base64',
    default_format = CASE default_format WHEN 'mihomo' THEN 'uri-plain' ELSE default_format END
WHERE formats = 'uri-plain,uri-base64,mihomo';
UPDATE subs_links
SET format = NULL
WHERE format = 'mihomo';

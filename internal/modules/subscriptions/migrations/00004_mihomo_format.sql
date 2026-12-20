-- +goose Up
UPDATE subs_subscriptions
SET formats = 'uri-plain,uri-base64,mihomo'
WHERE formats = 'uri-plain,uri-base64';

-- +goose Down
UPDATE subs_subscriptions
SET formats = CASE
    WHEN trim(replace(replace(',' || formats || ',', ',mihomo,', ','), ',,', ','), ',') = '' THEN 'uri-plain'
    ELSE trim(replace(replace(',' || formats || ',', ',mihomo,', ','), ',,', ','), ',')
END
WHERE ',' || formats || ',' LIKE '%,mihomo,%';
UPDATE subs_subscriptions
SET default_format = CASE
    WHEN instr(',' || formats || ',', ',uri-plain,') > 0 THEN 'uri-plain'
    ELSE substr(formats, 1, CASE WHEN instr(formats, ',') > 0 THEN instr(formats, ',') - 1 ELSE length(formats) END)
END
WHERE default_format = 'mihomo';
UPDATE subs_links
SET format = NULL
WHERE format = 'mihomo';

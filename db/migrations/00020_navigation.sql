-- +goose Up
CREATE TABLE navigation_links (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id uuid REFERENCES users(id) ON DELETE CASCADE,
    title text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('web', 'app')),
    target text NOT NULL,
    position integer,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX navigation_links_owner_idx ON navigation_links(owner_id);

CREATE TABLE navigation_preferences (
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    link_id uuid NOT NULL REFERENCES navigation_links(id) ON DELETE CASCADE,
    favorite boolean NOT NULL DEFAULT false,
    hidden boolean NOT NULL DEFAULT false,
    position integer,
    PRIMARY KEY (user_id, link_id)
);
CREATE INDEX navigation_preferences_link_idx ON navigation_preferences(link_id);

INSERT INTO navigation_links(title, kind, target, position) VALUES
    ('国家法律法规数据库', 'web', 'https://flk.npc.gov.cn/', 1),
    ('中国裁判文书网', 'web', 'https://wenshu.court.gov.cn/', 2),
    ('中国执行信息公开网', 'web', 'https://zxgk.court.gov.cn/', 3);

-- +goose Down
DROP TABLE navigation_preferences;
DROP TABLE navigation_links;

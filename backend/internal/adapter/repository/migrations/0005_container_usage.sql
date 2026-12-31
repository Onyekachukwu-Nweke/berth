-- 0005: CPU and memory used by each deployment service, kept at four levels of
-- detail. berth reads every server's containers every few seconds and adds what
-- was used to a row at each level; old rows of the finer levels are deleted.

CREATE TABLE container_usage (
	-- raw (one row per reading), minute, hour or day.
	resolution       TEXT             NOT NULL,
	deployment_id    TEXT             NOT NULL,
	service          TEXT             NOT NULL,
	-- When a raw reading was taken, or the start of the bucket in UTC.
	bucket           TIMESTAMPTZ      NOT NULL,
	-- Time the readings in the row cover, in seconds.
	seconds          DOUBLE PRECISION NOT NULL,
	-- CPU time used, in seconds. cpu_seconds / seconds is the average number of
	-- busy cores; summed over a day it gives CPU-hours.
	cpu_seconds      DOUBLE PRECISION NOT NULL,
	-- The most cores busy over any one reading in the row.
	cpu_peak         DOUBLE PRECISION NOT NULL,
	-- Memory in use multiplied by the time it was in use. Divided by seconds it
	-- is the average memory; summed over a day it gives GB-hours.
	mem_byte_seconds DOUBLE PRECISION NOT NULL,
	-- The most memory in use at any reading in the row, in bytes.
	mem_peak         BIGINT           NOT NULL,
	-- The latest memory limit, in bytes; 0 for none.
	mem_limit        BIGINT           NOT NULL,
	PRIMARY KEY (resolution, deployment_id, service, bucket)
);

-- For deleting old rows of a level.
CREATE INDEX container_usage_age ON container_usage (resolution, bucket);

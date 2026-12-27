-- Agents connect to Huginn and Muninn directly, so grants no longer carry optional tools.
DROP TABLE huginn_interactions;
ALTER TABLE oauth_grants DROP COLUMN tools;

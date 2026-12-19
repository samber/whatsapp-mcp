-- Per account, the pairs of WhatsApp's hidden ids (LID) and phone numbers.
-- whatsmeow keeps one such map for the whole database (whatsmeow_lid_map, no
-- account column), shared by every linked device: this table replaces it, one
-- map per device, so a pair one account learns is never read by another. The
-- shared table stays empty (WhatsmeowContainer clears it at each start).
-- our_jid is the device JID as whatsmeow writes it in its own per-device
-- tables ("user:device@server"). lid and pn are user parts, as in
-- whatsmeow_lid_map. Phone numbers of third parties, in clear. No foreign key:
-- the table lives beside whatsmeow's tables, which the whatsmeow pool owns;
-- Store.DeleteDevice and the hourly sweep remove the rows of a device.

CREATE TABLE account_lid_map (
    our_jid TEXT NOT NULL,
    lid     TEXT NOT NULL,
    pn      TEXT NOT NULL,
    PRIMARY KEY (our_jid, lid)
) STRICT;

CREATE UNIQUE INDEX account_lid_map_pn ON account_lid_map (our_jid, pn);

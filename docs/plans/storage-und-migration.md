# Storage, Pre-Copy und HA für srv

**Planungsstand: 18. Dezember 2026.** Zuerst verkürzen wir die Ausfallzeit bestehender Btrfs-VMs bei Wartungen. Danach bekommen VMs optional ein LVM-Rootfs mit demselben Funktionsumfang. DRBD für die Übernahme ganzer VMs folgt als eigenständige Ausbaustufe.

Dieses Dokument beschreibt den Zielzustand. Die Befehle, Konfigurationsschlüssel und Zahlenbeispiele sind Entwürfe. Für den heutigen Betrieb gelten [Cold Migration](../getting-started/multi-host.md), [Volumes](../tasks/volumes.md) und [Backup und Restore](../tasks/backup-and-restore.md).

## Was feststeht

| Bereich | Entscheidung | Konsequenz |
| --- | --- | --- |
| Orbs | Btrfs bleibt Pflicht. | Viele kurzlebige Gäste teilen die Blöcke derselben unveränderlichen Basis. Kein Kopieren auf ein eigenes LV pro Orb. |
| VMs | Btrfs bleibt Standard. LVM Thin und Thick sind gleichwertige Optionen. | Bestehende VMs bleiben unverändert. Die Systemdisk lässt sich im ausgeschalteten Zustand in beide Richtungen verschieben. |
| Datenbanken | Blockgeräte gehen direkt an Firecracker. | Keine zusätzliche Btrfs-Image-Datei im laufenden Datenpfad. Btrfs bleibt für Images, Vorlagen und lokale Backups verfügbar. |
| Backups | Jedes lokale Backup lässt sich einzeln wiederherstellen. | Sparse-Images teilen unveränderte Bereiche über Reflinks. Thin ermittelt Änderungen standardmäßig über `thin_delta`, je Pool abschaltbar. |
| Migration | Pre-Copy für laufende VMs, auch für bestehende Btrfs-VMs. Cold Migration bleibt erhalten. | Automatischer Wechsel mit Zeitbudget oder manuelle Übergabe mit optionaler periodischer Synchronisierung. Kein Transfer laufender Prozesse oder des RAM. |
| Ressourcen | Jeder Host begrenzt Senden, Empfangen, Lesen und Schreiben getrennt. | Operationen teilen sich Budgets, Prioritäten und I/O-Gruppen. Ohne Konfiguration gilt die Gruppe `default` ohne neue Limits. |
| HA | Ziel ist die Übernahme einer ganzen VM einschließlich ihrer Disks. | Zwei Datenhosts, unabhängiger diskless Witness, zunächst manuelle Übernahme. Keine Replikation der gesamten srv-Datenbank. |

Die folgenden Phasen beschreiben den Umsetzungsvorschlag. **Eine Phase ist erst abgeschlossen, wenn ihre Abnahmekriterien erfüllt sind.** Die Tests der späteren Phasen erweitern die früheren. Einzelne Zwischenschritte schalten noch keine unvollständige LVM-Unterstützung für Benutzer frei.

## 1. Btrfs-VMs vor dem Shutdown übertragen

Heute prüft [der Router](../../internal/front/front.go) Ziel, Speicherpolitik und direkte SSH-Route. [PrepareMigration](../../internal/provision/migration.go) sperrt und stoppt die Quelle. Erst dann erzeugt [der Runner](../../internal/vmrunner/migration_disk.go) einen schreibgeschützten Snapshot. Er nutzt gegebenenfalls die bekannte Image-Basis als Parent. Zusätzliche Volumes und ihre lokalen Sicherungskopien laufen vollständig durch den Archivtransfer.

Bei Pre-Copy verschiebt der [Quellhost](../../internal/service/migration_host.go) die erste Kopie vor den Shutdown. Er koordiniert die Migration ohne `srv-front`. Die Quelle prüft den SSH-Hostschlüssel des Ziels. Das Ziel vertraut für eingehende Migrationen nur den konfigurierten Tailscale-Knoten. Nach bestätigtem Import darf die Quelle die zuvor laufende VM einmal starten. Das [optionale Frontend](../getting-started/multi-host.md#migrate-without-srv-front) kann den Auftrag an die Quelle weiterreichen.

### Bedienung und Zeitbudget

Direkte SSH-Aufrufe für eine laufende VM:

```text
ssh srv-a migrate pg --to b --max-downtime 30s
ssh srv-a migrate pg --to b --prepare --sync-interval 5m
ssh srv-a migrate status pg
ssh srv-a migrate sync pg
ssh srv-a migrate commit pg
ssh srv-a migrate abort pg
ssh srv-a migrate pg --to b --cold
```

Die ersten beiden Zeilen sind Alternativen. `--prepare` allein kopiert einmal. Nur `--sync-interval` plant weitere Runden, niemals einen automatischen Wechsel. `commit` beendet die Planung, wartet auf eine laufende Runde und prüft das Budget erneut. `--cold` wählt ausdrücklich den bisherigen Ablauf. Eine bereits gestoppte VM bleibt nach der Migration gestoppt. `--pool` bleibt für den **RAM-Pool** reserviert, `--storage` bezeichnet den Zielpool der Systemdisk.

Das Budget ist optional. Pro Versuch gibt es höchstens fünf Deltarunden. Die Quelle rechnet mindestens mit der letzten Deltamenge und projiziert sie anhand des Snapshot-Abstands bis zum Shutdown. Für Zusatzdisks, deren Backup-Slots und Logs zählt die volle Restmenge. Auf die Übertragungszeit schlägt sie 50 % auf. Dazu kommen die gemessene Vorbereitungs- und Prüfzeit und pauschal 15 Sekunden für Shutdown, Import und Boot. Vor der Veröffentlichung liest das Ziel die gesamte Systemdisk erneut. Dafür setzt die Quelle vorsichtshalber die Dauer der letzten vollständigen Deltarunde an.

Beispiel: 2 GiB Rest bei 256 MiB/s ergeben mit Reserve 12 Sekunden. Zusammen mit der Pauschale sind das bereits 27 Sekunden. Bei einem Budget von 30 Sekunden bleiben nur 3 Sekunden für das Rootfs-Delta samt Prüfungen. Bei 128 MiB/s reichen schon die 39 Sekunden für Zusatzdaten und Pauschale, um den Wechsel abzulehnen. Bei fehlenden Messwerten, veralteter Schätzung oder ausbleibender Konvergenz erneut synchronisieren oder pausieren. **Kein stiller Wechsel zu Cold Migration.** Das Budget ist eine Startbedingung, keine Garantie nach dem Shutdown.

### Zustände und Wiederanlauf

Die laufende Vorbereitung braucht eigene Zustände. Das heutige interne `prepared` bedeutet bereits gestoppt und gesperrt. Es darf nicht zugleich eine laufende VM bezeichnen. [SQLite](../../internal/store/migration.go) bleibt maßgeblich für den Auftrag, die Runner für die Identität ihrer Snapshots und Empfangsbestätigungen.

| Zustand | Quelle | Ziel und Wiederanlauf |
| --- | --- | --- |
| Vorprüfung | Noch keine Änderung. Fähigkeiten beider Hosts, Route, Berechtigungen, freien Platz für Zwischenstände und Zielzuordnung prüfen. | Bei Fehler vor der ersten Kopie abbrechen. Auch Cold Migration braucht an den Absender gebundene Empfangsbelege. Alte Gegenstellen zuerst aktualisieren. |
| Kopieren | Gast läuft. Eine Runde pro Auftrag. VM-ID, Ziel, Token, Disk-Identitäten und Generation festhalten. | Nur in einen privaten, nicht startbaren Bereich empfangen. Unvollständige Generation nie als Parent verwenden. |
| Bereit oder pausiert | Gast läuft. Letzte bestätigte Generation, Zeitpunkt, Budget und nächster Termin bleiben erhalten. | `sync` setzt auf der letzten beidseitig bestätigten Runde auf. `abort` verwirft nur den zugehörigen Zwischenstand. |
| Übergabe | Unter Instanzsperre die dauerhafte Startsperre setzen, dann sauber stoppen. Tatsächlichen Stillstand prüfen. | Letzte Deltas, Metadaten und Logs übernehmen. Bei Fehler bleiben beide Starts gesperrt, bis der Importstatus geklärt ist. |
| Import bestätigt | Quelle bleibt dauerhaft gesperrt. | Erst nach dauerhaftem Import und Bestätigung der Quellsperre den vormals laufenden Gast starten. Bei verlorener Antwort den Beleg zum Token prüfen, nicht erneut importieren. |
| Abschluss | Nur eindeutig zugeordnete Transferreste entfernen. | Scheitert der Gaststart, am Ziel reparieren. Kein automatischer Rückstart der Quelle. |

Vor der Übergabe sperrt der Auftrag konkurrierende Migration, Resize, Attach/Detach, Storage-Wechsel, Restore, Upgrade und Löschen. Gastzugriff und Monitoring bleiben möglich. Online-Backups dürfen eigene Snapshots unter derselben kurzen Aufnahmesperre anlegen. Keinen Instanz-Lock während minutenlanger Netzübertragung halten. Bei einem unabhängigen Gaststopp die Automatik pausieren und den Startwunsch neu prüfen.

Der Quellhost speichert die Termine in `state/precopy.db` und fordert für jede Runde neue Tickets vom Ziel an. Er prüft Berechtigung, Hostschlüssel und Auftrag erneut. Das Intervall läuft ab Rundenende. Nach fünf vorübergehenden Fehlern pausiert der Timer bis zum nächsten erfolgreichen manuellen `sync`. Bei Gaststopp oder neuer Start-ID pausiert er sofort. Dann den Auftrag abbrechen und neu vorbereiten. Aufträge verfallen nicht. Geht der Koordinator dauerhaft verloren, kann ein Administrator auf der Quelle mit `migration cancel-precopy NAME JOB_ID` den Live-Auftrag abbrechen. Das Journal behält die Referenzen für die spätere Bereinigung. `commit` beendet den Timer auch dann, wenn die Quelle wegen des Budgets online bleibt.

### Datenübertragung und Integrität

1. Für die erste Runde die vorhandene Basis nur bei passender UUID und passendem Manifest verwenden. Sonst vollständiges `btrfs send`. Die bestehende VM braucht keine Konvertierung.
2. Pro Folgerunde einen neuen Read-only-Snapshot erzeugen und mit `btrfs send -p` gegen den letzten bestätigten Snapshot senden. Ursprüngliche Image-Basis und kurzlebige Runden-Parents getrennt verwalten. Quell- und Empfangs-UUID, Größe und Generation prüfen. Alten Parent erst nach dauerhafter Bestätigung freigeben.
3. Zusatz-Images sind Dateien, keine eigenen Rootfs-Subvolumes. Ihre unveränderlichen Reflink-Kopien und die lokalen Backup-Slots gesondert erfassen. Als ersten Versuch Generationen in einem dedizierten Transfer-Subvolume aufbauen und die tatsächlichen Sendemengen messen. Bis ein sicherer Deltaweg existiert, volle Kosten ansetzen. Abgehängte Disks nicht vergessen.
4. Die [heutige SHA256-Prüfung](../../internal/coldstore/disk.go) zunächst beibehalten und separat messen. Ein kleiner Sendestream bedeutet noch keinen kurzen Cutover. Vollständige Verifikation auf beiden Hosts ins Budget einrechnen.

**Offener Nachweis:** Kann der Runner alle geänderten logischen Bereiche einschließlich Löchern, Klonen, Überschreiben und Truncation vollständig erfassen? Erst dann eine versionierte Prüfung mit positionsgebundenen Chunk-Hashes und Gesamtgröße erproben. Sie ergibt nicht denselben Wert wie SHA256 der gesamten Datei. Keine stille Umdeutung alter Manifeste. Bei fehlendem Nachweis vollständig prüfen oder vor dem Shutdown pausieren.

**Abnahme:** Zwei laufende Btrfs-VMs mit gemeinsamer Basis, eine ohne bekannte Basis und eine gestoppte VM migrieren. Während der Übertragung unterschiedliche Daten am Anfang, in der Mitte und am Ende schreiben, Dateien kürzen und Löcher erzeugen. Vollständige unabhängige Hashes des finalen Quellstands und des Ziels vor dem Boot vergleichen. Gastdienst von außen abfragen, Ausfallzeit und NIC-Bytes gegen Cold Migration messen. Bei zu hoher Änderungsrate läuft die Quelle weiter. Abbruch, doppelte Nachrichten, verlorene Bestätigung und Prozessende an jedem Zustandswechsel dürfen nie zwei startberechtigte VMs erzeugen.

## 2. Transfers begrenzen, ohne Gäste zu drosseln

Phase 1 erlaubt pro Quellhost eine Hintergrundrunde gleichzeitig, ohne Bandbreitenlimit. Prometheus erfasst aktive und wartende Transfers, gesendete und empfangene Bytes, vollständige Scans der Quell-Snapshots, aktive Aufträge und das Alter des ältesten bestätigten Snapshots. SQLite speichert `migration-round` zusammen mit der Bestätigung. Nach erfolgreichem Zielstart meldet der Koordinator `migration-cutover` an die Quelle. Geht diese Meldung verloren, bleibt die Migration abgeschlossen.

In Phase 2 setzen beide Hosts die Limits auch für Backups, Restore, Verifikation und Storage-Wechsel durch.

Die [bestehende Pool-Konfiguration](../tasks/volumes.md) verwendet Strings. Diese bleiben gültig. Vorschlag für additive Felder in der root-eigenen `volumes.json`:

```json
{
  "pools": {"fast": "vg0", "thin": "vg0/pool", "test": "vg1/pool"},
  "devices": {"db": "/dev/vdb"},
  "io_groups": {
    "default": {"read": "800MiB/s", "write": "500MiB/s"},
    "production": {"read": "1500MiB/s", "write": "800MiB/s"}
  },
  "pool_options": {
    "fast": {"io_group": "production"},
    "thin": {"io_group": "production"},
    "test": {"incremental_backup": false}
  }
}
```

`fast` und `thin` teilen dasselbe Budget. Btrfs und alle nicht zugeordneten Geräte nutzen `default`. Fehlende Limits bleiben unbegrenzt. Unbekannte Gruppen, ungültige Einheiten und widersprüchliche Optionen vor dem ersten Auftrag ablehnen. Neue Felder erst nach dem Runner-Upgrade installieren.

| Ressource | Vorgeschlagene Steuerung | Beispiel |
| --- | --- | --- |
| Netzwerk | `SRV_TRANSFER_NETWORK_SEND` und `SRV_TRANSFER_NETWORK_RECEIVE` pro Host | A sendet, B empfängt. Eine lokale Kopie verbraucht kein Netzwerkbudget. |
| Disk | `SRV_TRANSFER_DISK_READ` und `SRV_TRANSFER_DISK_WRITE` zusätzlich zu Gruppenlimits | Backup von `thin` liest aus `production` und schreibt nach `default`. |
| Auftrag | `--bandwidth` und `SRV_TRANSFER_CONCURRENCY` | Ein Auftrag kann sein Limit nur senken. Parallele Aufträge teilen weiterhin die Hostbudgets. |

Der Runner vergibt über [transfer](../../internal/transfer) gemeinsame Byte-Kontingente für Dienst und Runner. Er belastet Host und Gruppe vor der Freigabe. Ein Stream darf das Kontingent höchstens 100 ms nutzen. Bei der nächsten Vergabe gilt die Reihenfolge Cutover, Restore, manueller Transfer, periodischer Sync, automatisches Backup. Wartende Aufträge steigen pro Sekunde um eine Stufe auf. Keine Priorität überschreitet das Hostlimit.

Für LVM bleiben die Zuständigkeiten getrennt. Der Runner prüft die Gerätezuordnung und bestimmt den Pool aus dem Claim. Die [Zielkopie](../../internal/vmrunner/volume_target.go) zählt das Schreiben und das erneute Lesen zur Verifikation beim Zielpool. Der Quellpfad zählt das Lesen beim Quellpool. Der lokale RPC verbraucht kein Netzwerkbudget. Das gilt später auch für Drive 0. `incremental_backup` wird bisher nur auf widersprüchliche Angaben geprüft, die Delta-Ermittlung folgt in Phase 4.

[PayloadAdmission](../../internal/storage/payload.go) prüft in beiden Prozessen vor dem Warten auf den Dateilock, ob ein Auftrag zum reservierten Cutover gehört. Die Reservierung bindet VM-Name, Quell-ID, Token und Peer. Sie ersetzt weder den an Kindprozesse vererbten Lock noch die Prüfung der Geräteidentität. Der Dienst schützt zusätzlich auf beiden Hosts die Lücken zwischen den RPCs vor Host-Snapshots.

Stream-Bytes messen keine physischen Disk-Zugriffe. Für externe Helfer, Btrfs-CoW und gepufferte Schreibvorgänge in einer separaten Transfer-cgroup `io.max` und `io.stat` auf den tatsächlichen Geräten prüfen. Nie die Gast-cgroup oder den ganzen Runner begrenzen. Vor Freigabe dokumentieren, welche Grenzen logisch und welche physisch wirken. Produktive DRBD-Schreibzugriffe bleiben außen vor.

**Abnahme:** Gleichzeitiges Backup und zwei Migrationen mit asymmetrischen Limits ausführen. Gleiche Gruppe teilt, unabhängige Gruppen nutzen freie Kapazität, das Hostlimit bleibt wirksam. Netzwerk und Disk getrennt messen, kurze Bursts ausweisen. Unter Last muss ein Cutover vorankommen. Alte Konfiguration ohne neue Schlüssel unverändert testen.

## 3. Die Systemdisk als verwaltetes LV betreiben

Den [Btrfs-Clone-Pfad](../../internal/provision/base_disk.go) für Orbs und lokale Image-VMs erhalten. Für LVM-VMs das ext4-Image zunächst wie bisher erstellen und anpassen. Danach kopiert der Runner seinen Inhalt auf ein geprüftes LV. Die Konvertierung ändert den Datenträger, nicht das Gastdateisystem.

```text
ssh srv create pg --storage thin
ssh srv disk move pg --storage fast
ssh srv disk move pg --storage btrfs
```

1. In Modell und SQLite eine eindeutige Rootfs-Zuordnung ergänzen. Bestehende Einträge bleiben Images. Rootfs und Daten-ID `rootfs` dürfen nie denselben Claim adressieren. Kein beliebiger Hostpfad aus CLI oder Import. Poolwahl und Gerätewechsel behalten die Admin-Grenze der Block-Volumes.
2. [Geräteansprüche](../../internal/vmrunner/block.go) und [Jail-Einbindung](../../internal/vmrunner/mounts.go) auf Drive 0 erweitern. Der Runner prüft Geräteidentität, Größe, Belegung und Thin-Zeroing. Der Dienst erhält keinen direkten Gerätezugriff. Dateiprüfung und `chmod` des Image-Pfads nur für Images ausführen.
3. Bei gestoppter VM das Ziel reservieren, vollständig beschreiben, synchronisieren und verifizieren. Den Wechsel von Image zu LV, LV zu LV und zurück im Stil von [volume_target.go](../../internal/provision/volume_target.go) journalisieren. Bis zur dauerhaften Umschaltung bleibt das Original maßgeblich. Danach nur noch dessen Freigabe wiederholen. Bei verlorener Antwort zuerst die Operations-ID abgleichen.
4. Größenänderung und Dateisystemprüfung im Runner ausführen. LV zuerst erweitern, dann ext4. Bei Abbruch die tatsächliche Gerätegröße prüfen und den fehlenden Schritt fortsetzen. Kein automatisches Schrumpfen. Platz für Staging, physische VG-Extents und Thin-Metadaten getrennt prüfen.

**Abnahme:** Thin und Thick jeweils erstellen, booten, vergrößern, prüfen, verschieben und löschen. Daten und UUID nach Hin- und Rückweg vergleichen. Falsche Gerätezuordnung, ENOSPC und Absturz vor und nach dem Wechsel testen. Viele Orbs aus einer Basis starten und physische Btrfs-Belegung und Startzeiten gegen den unveränderten Pfad vergleichen.

## 4. Backups und vollständige LVM-Funktionsabdeckung

### Jedes Backup bleibt ohne seine Vorgänger lesbar

Der [Runner](../../internal/vmrunner/block_snapshot.go) erstellt heute für Daten-LVs temporäre Snapshots. Thick reserviert dazu rund ein Viertel der LV-Größe im VG. Der [Provisioner](../../internal/provision/volume_capture.go) prüft die Länge und schreibt Sparse-Images. Das Rootfs nutzt heute einen [Btrfs-Snapshot](../../internal/provision/backup.go). Diesen Weg für Image-Rootfs beibehalten.

Für LVM-Rootfs und Daten-LVs zunächst alle benötigten Snapshots aufnehmen, danach streamen. Die [gruppierte Aufnahme für Offsite](../../internal/provision/offsite.go) als Ausgangspunkt prüfen. Online-Backup garantiert zunächst Crash-Konsistenz je Disk. Ein zeitlicher Abstand zwischen Daten- und WAL-Snapshot kann eine Datenbankwiederherstellung verhindern. Ohne koordinierten Schreibstopp keine gemeinsame Konsistenz versprechen. Bestehende RAW- und Ausschlussregeln bleiben gültig.

Beim ersten Backup ein vollständiges Sparse-Image erzeugen. Danach das letzte bestätigte Image per Reflink in einen privaten Arbeitsbereich klonen. Für Thick und Thin ohne Tracking alle Bereiche vergleichen und nur Unterschiede schreiben. Reine Nullbereiche im Klon lochen, damit alte Bytes verschwinden. Fehlende Basis oder nicht verfügbare Reflinks erfordern ein neues Vollimage. Historische Backups bleiben eigenständig löschbar.

### Thin liest im Normalfall nur geänderte Nutzdaten

1. Pro Disk genau eine bestätigte lokale Backup-Referenz halten: geschützter Thin-Snapshot plus unveränderliches Backup-Image. Pool- und LV-UUID, Snapshot-UUID, Thin-ID, Größe, VM-Inkarnation und Backup-Generation binden. Die numerische Thin-ID allein kann wiederverwendet werden.
2. Neuen Snapshot erzeugen. Den Zugriff auf den Metadaten-Snapshot pro Pool serialisieren. [thin_delta](https://man.archlinux.org/man/core/thin-provisioning-tools/thin_delta.8.en) mit `--metadata-snap` auf zwei unveränderlichen, für den Vergleich inaktiven Snapshots ausführen. Niemals ungeschützte Live-Metadaten lesen. Reservierung auch bei Fehlern kontrolliert freigeben.
3. Alt nach neu vergleichen. Unveränderte Zuordnungen teilen, neue und geänderte Bereiche aus dem neuen Snapshot lesen. Nur noch im alten Stand belegte Bereiche bei garantierter Nullsemantik lochen, sonst aus der Quelle rekonstruieren. Einheiten gegen die Pool-Blockgröße prüfen. Unvollständige oder ungültige Ausgaben verwerfen.
4. Dateien und Manifest dauerhaft veröffentlichen, neue Referenz bestätigen, danach die alte löschen. Die [heutige Stream-Bestätigung](../../internal/vmrunner/block_snapshot.go) setzt die Entfernung des Snapshots voraus. Für gehaltene Referenzen einen eigenen bestätigten Abschluss und eine Recovery-Regel einführen. Ein temporärer und ein bestätigter Snapshot dürfen bei der Bereinigung nicht verwechselt werden.
5. Nach Restore, Resize, Poolwechsel, Verlust der Basis oder unsicherer Zuordnung die Optimierung verwerfen. Bei gültiger Quelle vollständig sichern. Bei falscher Geräteidentität, defektem Aufnahme-Snapshot oder Platzmangel abbrechen und die letzte Sicherung erhalten. Pool-Daten und Metadaten überwachen. Bei kritischem Druck unbenutzte Referenzen kontrolliert freigeben, niemals einen aktiven Leser unterbrechen. Schwellen durch Lasttests festlegen.

Der Backup-Stand ist unabhängig von den Parents für Migration und Offsite. Ein erfolgreicher lokaler Lauf darf keinen anderen Verbraucher vorziehen. Für Thick bleibt der Vollvergleich der sichere Weg. [dm-era](https://docs.kernel.org/admin-guide/device-mapper/era.html) erst nach getrenntem Nachweis lückenloser Schreibverfolgung und Messung der zusätzlichen Latenz erwägen.

### Freigabematrix für Btrfs, Thin und Thick

| Funktion | Abnahme je Storage-Typ |
| --- | --- |
| Lokales Backup, Host-Snapshot, External und Offsite | Laufende und gestoppte VM sichern. Vollständigkeit, Ausschlüsse, abgehängte Volumes und unabhängige Volume-Backups prüfen. Aus jedem Format auf einem frischen Host booten. |
| Restore | Bestehenden Zielpool standardmäßig erhalten. Bei fehlender Zuordnung explizites Ziel verlangen. Neues LV vor dem Wechsel prüfen. [Restore-Journal](../../internal/provision/restore_journal.go) auch für gemischte Datei- und Gerätewechsel erweitern. Keine stillschweigende Umstellung auf Btrfs. |
| Export, Import und Cold Migration | Alle neun Kombinationen aus Quell- und Zieltyp mit ungleichen Disk-Größen prüfen. Portable Inhalte statt lokaler Tokens übertragen. Neue Empfänger lesen alte Archive. |
| Templates, Clone, Kernel-Upgrade und Rollback | Vorlage aus gestoppter VM erzeugen, Gastidentität wie bisher bereinigen und unabhängigen Clone booten. Rollback darf Daten-Volumes nicht zurücksetzen. |
| RAM speichern und fortsetzen | Nur srv kontrolliert die Disks. Der [Runner](../../internal/vmrunner/ram_lv.go) synchronisiert die LVs bei pausiertem Gast und setzt sie nach dem Ende von Firecracker dauerhaft auf read-only (`sealing` → `sealed`). Vor dem Entsperren prüft er Reihenfolge, Claim, Identität, Größe und Schreibschutz aller LVs ohne Vollscan. Er speichert `opening` vor der ersten Freigabe. Nach einem Abbruch in dieser Phase erlaubt er nur noch `start --discard-state`. Externe Schreibzugriffe mit vorübergehend aufgehobenem Schutz kann er nicht erkennen. |
| Auslagerung und Rückholung | Für alle heute auslagerbaren Image-VMs den entsprechenden LVM-Ablauf einschließlich Zielpool und abgebrochener Rückholung testen. Keine Änderungen am Orb-Lifecycle. |

**Abnahme der Optimierung:** Jede inkrementelle Generation byteweise mit einem unabhängigen Vollabzug desselben Snapshots vergleichen. Nullübergänge, Discard, letzte Teilblöcke, volle Pools, verlorene Basis und Absturz zwischen Veröffentlichung und Referenzwechsel testen. Vorgänger löschen und jeden verbliebenen Stand wiederherstellen. Bei geringer Änderung tatsächlich gelesene Nutzdaten messen. `fio` und `pgbench` mit und ohne gehaltenen Snapshot vergleichen, insbesondere p95/p99 der Schreib- und `fsync`-Latenzen.

## 4.5. Nach einem Abbruch den nächsten sicheren Schritt bestimmen

Die Phasen ergeben sich aus den vorhandenen Journalen. Ein Neustart braucht keine Umstellung der gespeicherten Daten. Für die Entscheidung zählt jeweils der Nachweis, den die Operation vor dem Abbruch hinterlassen hat:

| Vorgang | Entscheidung bei Wiederholung |
| --- | --- |
| Stop | SQLite hält den Auftrag zur RAM-Sicherung fest. Der Runner prüft am Startbeleg, ob er den Gast schon eingefroren oder den Wechsel zum normalen Shutdown begonnen hat. Der LV-Schreibschutz bleibt ein eigener Ablauf. |
| Upgrade und RootFS-Wechsel | Die aktive SQLite-Bindung entscheidet, ob srv die neue Reservierung noch abbrechen darf oder das alte LV freigeben muss. Nach dem Wechsel kopiert srv die Disk nicht erneut. |
| Volume-Konvertierung | Das lokale Journal unterscheidet ausstehende, verifizierte und abzubrechende Kopien. Ein Neustart allein erlaubt keinen Schreibzugriff auf RAW. |
| Pre-Copy | Der Provisioner kann eine bestätigte Generation übernehmen, während ihr Vorgänger noch auf die Löschung wartet. `migrate commit` verlangt vorher eine frische Kopierrunde und muss dafür den Vorgänger löschen. Eine ausstehende Kopie blockiert den Cutover. |
| Thin-Backup | Nur der bestätigte Snapshot dient als Basis. Nach dem Wechsel kann eine verspätete Bestätigung den alten Snapshot nicht reaktivieren. |
| Cold Storage | Erst die Upload-Bestätigung erlaubt die lokale Löschung. Sobald srv die lokale Disk wieder als maßgeblich markiert, darf eine ältere Remote-Kopie sie nicht ersetzen. |

**Abnahme:** Übergangstabellen prüfen auch verbotene Aktionen. Die [Teststrategie](../reference/testing.md) kombiniert wiederholte Befehle und Neustarts in den Go-Modellen mit echten Gerätewechseln im Firecracker-Test.

## 5. Pre-Copy auf LVM und gemischte VMs erweitern

Die Übergabe aus Phase 1 bleibt für die gesamte VM gemeinsam. Die Quelle wählt das Verfahren pro Disk. Für Thin eigene Runden-Snapshots mit `thin_delta` verwenden. Bei abgeschalteter dauerhafter Backup-Referenz nur während der Migration temporäre Parents halten. Für Thick zunächst Snapshots vollständig vergleichen. Auch lokale Lesezeit für den finalen Vergleich zählt zur Ausfallzeit. Ein späterer Wechsel zu `dm-era` darf die Semantik nicht ändern.

Bei unterschiedlichem Zieltyp die Deltas in ein isoliertes Ziel-Image oder ein neu reserviertes LV einspielen. Ein Loch im Quellimage muss auch auf einem bereits beschriebenen Ziel Nullen ergeben. RAW ohne sicheren Online-Snapshot vorab kenntlich machen und keine ungesicherte Live-Kopie verwenden. Ist kein sicherer Weg innerhalb des Budgets möglich, die VM weiterlaufen lassen und `--cold` anbieten.

**Abnahme:** Btrfs-Rootfs mit Thin-Daten und Thick-WAL sowie umgekehrte Verteilung unter Schreiblast migrieren. Eine fehlgeschlagene Disk blockiert die gesamte Veröffentlichung. Beim Retry dürfen Generationen nicht vermischt werden. Pro Disk Verfahren, Transfermenge und Verifikationszeit ausweisen. Alle neun Storage-Kombinationen auch mit Pre-Copy prüfen.

## 6. DRBD erst nach gesicherter lokaler Wiederherstellung

Das [bestehende Runbook](../tasks/drbd-failover.md) repliziert den ganzen Datenbestand mit zwei Hosts und `quorum off`. Es gilt **nicht** für die geplante VM-HA. Der bisherige [Firecracker-Test](../../test/qemu/drbd-vm.md) belegt keine Übernahme einer Multi-Volume-Ressource mit Witness.

Vorschlag für den Pilot: pro VM eine DRBD-9-Ressource mit Single-Primary und Protocol C. Volume 0 enthält ext4 direkt auf dem replizierten Gerät, weitere Nummern bleiben den Daten-Disks stabil zugeordnet. Beide Hosts dürfen unterschiedliche VMs aktiv betreiben. Ein unabhängiger diskless Witness beteiligt sich am Quorum. Der Gast sieht ausschließlich die DRBD-Geräte, nie die darunterliegenden LVs.

Vor der Umsetzung entscheiden und im isolierten Pilot prüfen:

- Wie legen wir DRBD-Metadaten an, ohne bestehende Nutzdaten zu überschreiben? Zunächst neue Ziel-LVs und überprüfte Kopien bevorzugen. Rückweg vor dem ersten Schreibzugriff testen.
- Wie erhält der Peer die richtige Konfigurationsgeneration, Boot-Artefakte, Netzwerkidentität und benötigten Secrets? Start nur bei passender Konfiguration, gültigem Gerätebestand und eindeutiger Startberechtigung.
- Was geschieht bei Verlust des Quorums, getrenntem Replikationslink oder veraltetem Peer? Schreibverhalten und externe Abschaltung des bisherigen Hosts nachweisen. Ein Witness ersetzt kein Host-Fencing.
- Wie sichern wir einen konsistenten Stand über DRBD? Kein ungeprüfter Zugriff auf die Backing-LVs. Unabhängige Backups und getesteten Restore vor produktiver Freigabe verlangen.

**Abnahme:** Geplante Übergabe, Stromausfall, isolierter Primary, Witness-Ausfall, kombinierte Partition, veraltete Disk und Rückkehr des alten Hosts während des Resync testen. Bei unklarem Datenstand oder fehlendem Ausschluss des alten Schreibers bleibt der Peer passiv. Kein automatisches Failover oder Failback im ersten Pilot.

## Tests, Messwerte und Rollout

Die [Testübersicht](../reference/testing.md) beschreibt Voraussetzungen und Aufrufe. Zuerst `TestMigrationStateMachine` und `TestVolumeStateMachine` um laufende Runden, neue Disk-Zuordnungen und verlorene Antworten erweitern. Nach jedem simulierten Abbruch die Recovery zweimal ausführen und dieselben Besitzer, Daten und Sperren erwarten. Danach `go test ./...` und die betroffenen Pakete mit `-race` ausführen.

Für echte Btrfs-, LVM- und Firecracker-Abläufe die bestehenden QEMU-Szenarien `cluster` und `lifecycle` erweitern. DRBD separat mit `drbd` und `drbd-vm` sowie zusätzlichem Witness testen. Nur Wegwerfgeräte verwenden. Vorher und nachher dieselbe Schreiblast, Datenmenge und Bandbreite verwenden. Ergebnisse nach Storage-Typ und Verfahren vergleichen.

[Prometheus](../tasks/prometheus.md) erhält aggregierte Zähler für wartende und aktive Transfers, Drosselzeit, gelesene, geschriebene und übertragene Bytes, Full-Scan-Gründe und Snapshot-Alter. Runde, letzter bestätigter Stand, nächste Ausführung, geschätzte und gemessene Downtime gehören in Status und Ereignisse. Keine Tokens oder beliebigen VM-Namen als neue Metriklabels.

Neue Runner- und Transferfähigkeiten explizit aushandeln. Erst Runner und empfangende Dienste aktualisieren, dann Quellen und Frontend. Gemischte Versionen vor Quellstopp testen. Bestehende Datenbanken und laufende Cold-Migrationen müssen nach dem Upgrade lesbar bleiben. Vor Downgrade neue Aufträge beenden, Referenzen bereinigen und inkompatible Disk-Zuordnungen zurückführen. Keine alten Binärdateien auf unbekannte Zustände loslassen.

**Erster Umsetzungsschritt:** Im `cluster`-Test für eine laufende Btrfs-VM die heutige Ausfallzeit in Shutdown, Hashing, Transfer, Import und Gaststart aufteilen. Anschließend eine bestätigte Vorabgeneration und ein finales Delta mit unveränderter Vollprüfung ergänzen. Erst mit diesen Messwerten über die zusätzliche Komplexität inkrementeller Integritätsprüfung entscheiden.

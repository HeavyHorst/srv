# Storage, Pre-Copy und HA für srv

**Stand: 30. Dezember 2026.** Die Softwareabnahme bis 6.3g ist im Labor abgeschlossen. Die [Roadmap für LVM und HA](#612-roadmap-für-lvm-und-ha) trennt die nächsten Entwicklungsarbeiten von den Voraussetzungen für den ersten Pilotbetrieb. Eine Produktionsfreigabe steht aus.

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

[PayloadAdmission](../../internal/storage/payload.go) prüft in beiden Prozessen vor dem Warten auf den Dateilock, ob ein Auftrag zum reservierten Cutover gehört. Die Reservierung bindet VM-Name, Quell-ID, Token und Peer. Sie ersetzt weder den an Kindprozesse vererbten Lock noch die Prüfung der Geräteidentität.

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
| Lokales VM-Backup und Offsite | Laufende und gestoppte VM sichern. Vollständigkeit, Ausschlüsse, abgehängte Volumes und unabhängige Volume-Backups prüfen. Lokales Backup auf der ursprünglichen VM wiederherstellen, Offsite-Backup auf einem frischen Host booten. |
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

Eine VM hat einen Auftrag, eine bestätigte Generation und einen gemeinsamen Besitzerwechsel. Jede Disk kann ein anderes Kopierverfahren nutzen. Vorabstände dienen ausschließlich als Kopierbasis. Erst nach dem Stopp der Quelle entsteht der gemeinsame, bootfähige Endstand. RAM und laufende Prozesse bleiben außerhalb der Migration.

Der Runner legt gemischte Sätze in einem privaten Btrfs-Subvolume ab. Jede Disk beginnt an einer 64-KiB-Grenze. Das Ziel klont die Bereiche und entfernt die Füllbytes. So verschiebt etwa ein Archiv mit 16 MiB + 512 Bytes die nächste Disk nicht aus dem Klonraster. Das Manifest v9 bindet Reihenfolge, Größen, Zielpool und Vorgänger an einen Empfangsbeleg. Die Original-LVs bleiben im laufenden Gast direkte Blockgeräte.

Der gemeinsame Stream spart separate Empfangsjournale. Dafür nutzt die erste Runde eines gemischten Satzes kein bereits vorhandenes Basisimage. Jede Folgerunde vergleicht Datei-Images und Thick-LVs vollständig. `thin_delta` reduziert die Lesezugriffe auf Thin-LVs, die Inhaltsprüfung liest weiterhin den ganzen Satz. Der Fortschritt weist die Kopierzeit und lokalen Bytes pro Disk aus. Netzwerkbytes und Prüfzeit beziehen sich auf den gesamten Stream. `--storage` bestimmt das Rootfs. Zusatzdisks kommen wie bei Cold Migration als Images an.

### 5.1. Disk-Satz und Fähigkeiten vor der ersten Runde prüfen

Den [Provisioner](../../internal/provision/precopy.go) aus demselben Inventar wie bei der Cold Migration einen geordneten Kopierplan bilden lassen. Rootfs, angehängte und abgehängte Volumes sowie lokale Backup-Slots getrennt erfassen. Pro Eintrag Rolle, stabile Disk-ID, logische Größe, Quellidentität, Zielzuordnung und Verfahren festhalten. Logs bleiben im finalen Paket. Jeden Inhalt genau einmal übertragen und im Budget ansetzen.

Die bestehenden [Runner-Fähigkeiten](../../internal/vmrunner/migration_disk.go) um eine Version für Disk-Sätze ergänzen. Beide Hosts prüfen Verfahren, Zielpools, Platz für zwei Generationen und Snapshot-Reserven vorab. Der bisherige Btrfs-Pfad bleibt für kompatible Aufträge erhalten. Kann ein Host den Plan nicht ausführen, vor dem Stopp mit konkretem Grund abbrechen und `--cold` anbieten. Der Host prüft die Regeln auch ohne `srv-front`.

### 5.2. Unveränderliche Quellen und getrennte Parents

| Quelle | Erste Runde | Folgerunden und Kosten |
| --- | --- | --- |
| Btrfs-Rootfs auf Btrfs | Bestehenden Send/Receive-Pfad beibehalten. | `btrfs send -p` gegen den bestätigten Parent. |
| Datei-Image oder Btrfs auf LV | Aus schreibgeschütztem Snapshot oder Reflink lesen. | Unveränderliche Stände blockweise vergleichen. Bis zum Nachweis eines günstigeren Verfahrens beide Lesedurchläufe berechnen. |
| Thin-LV | Eigenen Migrations-Snapshot vollständig übertragen. | Die [Vergleichslogik des Runners](../../internal/vmrunner/block_snapshot_backup.go) für `thin_delta` wiederverwenden. Auch ohne dauerhafte Backup-Referenz temporäre Migrations-Parents halten. |
| Thick-LV | Vollständigen Stand aus einem überwachten COW-Snapshot lesen. | Den letzten bestätigten Stand mit dem neuen COW-Snapshot vollständig vergleichen. Bei ungültigem Snapshot die Runde verwerfen. Nach dem Stopp das Original-LV exklusiv zum Lesen öffnen und vollständig vergleichen. |
| RAW ohne sicheren Snapshot | Keine Live-Kopie. | Nur bei sicherem Offline-Kopierweg und ausreichendem Budget vollständig im Stillstand übertragen. Sonst Pre-Copy vorab ablehnen. |

Migration und Backup dürfen die Referenzen des jeweils anderen weder bestätigen noch löschen. VM-Inkarnation, Start-ID, Job, Generation, Vorgänger und Disk-Satz an die Empfangsbelege binden. Lokale Claims bleiben beim jeweiligen Host. Bei geänderter Zuordnung oder fremder Identität stoppen. Fehlt nur die Vergleichsbasis, eine neue Vollrunde bei laufender Quelle planen und das Budget neu bestimmen.

### 5.3. Eine Runde gemeinsam bestätigen

1. Die vorhandene `Pending`-Generation vor der ersten Reservierung speichern. Die Runner ordnen ihr alle Snapshots und privaten Zielobjekte zu. Keine eigene Zustandsmaschine pro Disk einführen.
2. Zunächst seriell unter den I/O- und Netzwerklimits aus Phase 2 übertragen. Auf dem Ziel ein privates Image oder LV aus dem bestätigten Stand ableiten. Wo kein günstiger Klon möglich ist, die lokale Kopie vor dem Stopp vorbereiten und deren Kosten messen. Niemals den bestätigten Stand überschreiben.
3. Offset, Länge, Reihenfolge und Grenzen jedes Bereichs prüfen. Löcher auf einem zuvor beschriebenen Ziel müssen als Nullen lesbar sein. Ohne garantierte Nullsemantik explizit Nullen schreiben. Die vollständige Inhaltsprüfung aus Phase 1 beibehalten und getrennt messen.
4. Erst wenn alle Zielobjekte dauerhaft geschrieben und geprüft sind, den vollständigen Disk-Satz quittieren. Die Quelle bestätigt die Generation einmal über [AdvancePreCopy](../../internal/provision/precopy.go). Erst danach den Vorgänger auf beiden Hosts freigeben.
5. Bei verlorener Antwort den gebundenen Beleg erneut abfragen. Fehlt ein Teil, bleibt der letzte bestätigte Satz gültig. Nur eindeutig zugeordnete temporäre Objekte bereinigen. Ein verspäteter Abbruch darf keinen Folgeauftrag treffen.

### 5.4. Den Stopp vom gemessenen Aufwand abhängig machen

Die bestehende Schätzung um lokale Vergleichszeit, Zielaufbau, Transfer und vollständige Prüfung pro Disk ergänzen. Serielle Zeiten addieren. Shutdown, Import, Boot und verbleibende Offline-Daten einmal pro VM ansetzen. Kleine Deltas liefern keine verlässliche Rate für Vollkopien. Bei fehlenden Messwerten, geändertem Disk-Satz oder überschrittenem Budget läuft die Quelle weiter. Der Status nennt die begrenzende Disk und den Grund.

`migrate commit` fordert wie bisher eine frische Runde an. Direkt vor dem Stopp Plan, Belege und Reserven erneut prüfen. Nach dem Stopp alle finalen Deltas gegen dieselbe bestätigte Generation bilden. Erst nach vollständiger Prüfung den bestehenden Besitzerwechsel ausführen. Bei unklarer Antwort bleiben die Startsperren erhalten, bis das Migrationsjournal den Besitzer eindeutig ausweist.

### 5.5. Abnahme und Freigabe

| Reihenfolge | Nachweis |
| --- | --- |
| 1. Modell vor Implementierung | `TestMigrationStateMachine` und `TestVolumeStateMachine` um gemischte Disk-Sätze erweitern. Fehler nach jeder Disk, verlorene Bestätigung, falschen Parent und doppeltes Cleanup einspeisen. Recovery zweimal ausführen. Nie zwei Startberechtigungen oder gemischte Generationen zulassen. |
| 2. Erster durchgängiger Fall | Im `cluster`-Test Btrfs-Root mit Thin-Daten unter Schreiblast migrieren. Nach der ersten Disk abbrechen, erneut übertragen und vor dem Boot alle finalen Inhalte unabhängig mit der gestoppten Quelle vergleichen. Backup-Parent vorher und nachher prüfen. |
| 3. Storage-Matrix | Alle neun Kombinationen aus Btrfs, Thin und Thick für Root und Daten prüfen. Btrfs-Root mit Thin-Daten und Thick-WAL sowie LV-Root mit Datei- und LV-Daten ergänzen. Discard, letzte Teilblöcke, volle Pools, COW-Überlauf, RAW, alte Runner und Neustarts abdecken. |
| 4. Leistung und Rollout | Cold und Pre-Copy mit identischer Last und Limits vergleichen. Pro Disk gelesene, geschriebene und übertragene Bytes sowie Vergleichs- und Prüfzeit ausweisen. Geschätzte Downtime der extern gemessenen Dienstunterbrechung gegenüberstellen. Budgetablehnung mit weiter erreichbarer Quelle belegen. Erst nach der gesamten Matrix freigeben. |

### 5.6. Alle Folgerunden inkrementell prüfen (Variante B mit Prüfalter C)

**Entscheidung:** Beide Hosts prüfen die erste Generation vollständig. Danach prüfen sie bei jedem manuellen und periodischen Sync, bei der frischen Live-Runde von `migrate commit` und beim finalen Cutover nur die betroffenen 4-MiB-Blöcke. Eine unabhängige Hintergrundprüfung begrenzt das Alter der letzten Vollprüfung. Der bisherige Vollmodus bleibt bis zur Freigabe Standard.

Im Firecracker-Vergleich mit dünn belegtem 8-GiB-Thin-Volume las der finale Vergleich im Median nur 2,75 MiB vom LV. Der gesamte finale Stream einschließlich 80-MiB-Rootfs umfasste 5,51 MiB, der HTTP-Dienst war dennoch 40,02 s unterbrochen. [Quelle](../../internal/vmrunner/cold_disk.go), [Empfang](../../internal/coldstore/disk.go) und [Import](../../internal/coldstore/local.go) lesen jeweils den gesamten Satz. Das sind zusammen 24 GiB plus 240 MiB logische Lesezugriffe. Die Phasenzeiten enthalten auch andere Arbeit. Vor der Optimierung die drei Prüfungen einzeln messen.

Zuerst nur gepackte Disk-Sätze aus Phase 5. `btrfs send -p`, Transferlimits, Eigentümerwechsel und der direkte LV-Zugriff von Firecracker bleiben erhalten. Der native Btrfs-Einzelroot, Cold Migration, Orbs und die Verifikation neu beschriebener Ziel-LVs bleiben zunächst unverändert. Bei Thick und Datei-Volumes entfällt damit noch kein Vollvergleich der Quelle.

#### Ein vollständiger Index pro Generation genügt

Eine kleine gemeinsame Go-Komponente `internal/diskhash` verarbeitet unveränderliche `ReaderAt`-Bereiche, logische Größen und Änderungsintervalle. Sie kennt weder LVM noch SSH, SQLite oder Backup-Retention. Die Aufrufer liefern die Grenzen, die Identitäten und den über `transfer` abgerechneten Leser. Keine zweite Kopierschleife für die Ermittlung geänderter Bytes.

- Je Disk ab Offset 0 in 4 MiB teilen. Den letzten Block genau bis zum logischen Ende lesen. Löcher und Discards zählen als Nullbytes. Füllbereiche des 64-KiB-Packformats müssen separat nachweislich null sein. Überlappende Intervalle vereinigen, auf ganze betroffene Blöcke erweitern und nie über eine Disk-Grenze lesen. Überlauf, Lücken im Index, falsche Längen und kurze Reads sind Fehler.
- Pro Block SHA-256 über die logischen Bytes speichern. Ein zweiter SHA-256 über den kanonischen Index bindet Formatkennung, Blockgröße, Disk-Rolle und ID, Größe sowie die geordnete Folge aus Blocknummer, Länge und Hash. Für den Satz die Disk-Indizes in Layout-Reihenfolge binden. Feste Zahlenbreiten, Big Endian und längenpräfixierte IDs mit Testvektoren festlegen. Kein Merkle-Baum. Eine Änderung kostet das Lesen der betroffenen Blöcke und einen linearen Durchlauf über die Hashliste.
- Nur die 32-Byte-Hashes als binäre Liste speichern. Position und Länge folgen aus der Geometrie. 8 GiB benötigen 64 KiB, 1 TiB benötigt 8 MiB reine Hashdaten. Die Liste liegt neben dem Objekt, außerhalb des gesendeten Subvolumes. Anzahl und Dateigröße vor dem Lesen aus dem validierten Layout ableiten, seitenweise verarbeiten und Platz für zwei Generationen reservieren. Kein großes JSON oder SSH-Argument.
- Beide Hosts bauen ihre Liste selbst. Über den authentifizierten Kontrollweg gehen nur Verfahren, Gesamtwert und Bindung an VM-Inkarnation, Start-ID, Job, Generation, Vorgänger samt Indexwert, Layout, Zielpool und Quell-UUID. Der lokale Beleg ergänzt Peer, lokale UUID und empfangene UUID. Der Hash allein authentifiziert keinen Absender. Den Gesamtwert nie als bisherigen `Object.SHA256` ausgeben.

#### Die Quelle und das Ziel ermitteln Änderungen getrennt

1. **Aushandeln.** Beide Runner und der koordinierende Dienst müssen die neue Version unterstützen, auch ohne `srv-front`. Eigenes Merkmal für Blockprüfung und neue Manifestversion nach v9. Den Modus beim Anlegen im vorhandenen Auftrag fixieren. Alte Peers und laufende v9-Aufträge bleiben bei Voll-SHA-256. Alte Leser müssen das neue Format ablehnen. Die [Coldstore-Validierung](../../internal/coldstore/protocol.go) für normale Objekte bleibt strikt. Nur für ausgehandelte Migrationsobjekte eine explizite Alternative zulassen, nie beide oder keine Prüfsumme.
2. **Basis prüfen.** Bei der Erstaufnahme lesen Quelle und Ziel den ganzen Satz und berechnen dabei den Index. Jede Folgerunde verwendet ausschließlich die letzte bestätigte Generation mit ihrem vollständigen Index. Beide Hosts prüfen vor jeder Runde und erneut unmittelbar vor dem Stopp Belege, Read-only-Status, Identität, Indexinhalt und Prüfalter. Die frische Live-Runde bleibt Pflicht, löst aber keinen Vollscan aus. Kapazität, aktuelle Messwerte und Downtime-Budget bleiben separate Voraussetzungen.
3. **Quelle.** [updateMigrationRange](../../internal/vmrunner/migration_set.go) merkt sich nur tatsächlich geschriebene oder gelochte Zielbereiche. `thin_delta` liefert Kandidaten, nicht die Prüfsumme. Änderungen am Pack einschließlich Größenänderungen müssen vollständig durch diesen Schreiber laufen. Nach Sync und Read-only-Umschaltung die betroffenen Blöcke aus dem fertigen Pack lesen, übrige Hashes aus dem geprüften Parent übernehmen. Erst danach den erwarteten Gesamtwert festschreiben. Keine Hashes aus einem laufenden Gast ableiten.
4. **Ziel.** Erstes Experiment: Auf dem Ziel nach `receive` lokal einen inkrementellen `btrfs send -p` vom geprüften lokalen Parent zum neuen Read-only-Subvolume erzeugen. Den lokalen Stream verwerfen, nachdem ein begrenzter Decoder alle potenziell geänderten Zielbereiche erfasst hat. Kein zweiter Netztransfer. Die tatsächlichen Bytes aus dem empfangenen Image lesen. Keine vom Sender gemeldete Bitmap als Beweis übernehmen. Den selbst berechneten Gesamtwert mit dem vorab gebundenen Sollwert vergleichen.
5. **Nachweis für den lokalen Vergleich.** Zunächst nur eine festgelegte Stream-Version für genau eine reguläre Datei unterstützen. Header, Prüfsummen, Pfade, Parent, Befehlsgrenzen, Ende und Prozesserfolg prüfen. Bei Writes und Klonen den Zielbereich markieren, bei Löchern und Kürzen auch entfernte Bereiche berücksichtigen. Ersetzung der Datei, unklare Historie, unbekannte Befehle oder zu viele Intervalle erlauben keine Übernahme unveränderter Hashes. Keine Auswertung von menschenlesbarem `receive --dump`, keine Annahme, dass `--no-data` alle Änderungen meldet. Ob der lokale Vergleich vollständig und schnell genug ist, entscheidet der Prototyp. Bis dahin keine Freigabe.
6. **Veröffentlichen.** Unter dem bestehenden Namespace-Lock den exakten Empfangsbeleg, die lokale Subvolume-Identität, Unveränderlichkeit und den Index erneut prüfen. Nur daraus direkt einen privaten beschreibbaren Snapshot erzeugen. Die Optimierung gilt ausschließlich für diesen unmittelbaren Import. Ein allgemeines `Clone` oder ein späterer Restore darf die Prüfung nicht überspringen. Vor dem Start bleiben Layout-, Größen- und Ziel-LV-Readback-Prüfungen Pflicht.

#### Variante C: Das Prüfalter läuft unabhängig vom Sync-Intervall

`max_full_verify_age` ist eine positive Dauer in der Host-Konfiguration mit optionaler Überschreibung unter `pool_options.<pool>` in `volumes.json`. Vorschlag für den Standard im inkrementellen Modus: `168h`. Btrfs ohne Pool verwendet den Hostwert. Bei mehreren beteiligten Pools gilt lokal die kürzeste anwendbare Frist. Jeder Host prüft seine eigene Frist mit seiner eigenen Uhr. Für eine Migration müssen beide zustimmen. Ein fehlender Poolwert erbt den Standard, ein ungültiger Wert oder `0` wird abgelehnt. `incremental_backup` steuert weiterhin nur die Ermittlung geänderter LV-Bereiche.

Jeder Host speichert im lokalen Prüfbeleg, **wann er zuletzt den gesamten Satz erfolgreich gegen den erwarteten Index geprüft hat**. Der Beleg bindet Generation, lokale UUID und Indexwert. Eine bestätigte Folgegeneration erbt diesen Zeitpunkt dauerhaft vom geprüften Parent, bevor dieser gelöscht werden darf. Sync, Retry, Neustart, Scrub und ein unveränderter Index setzen die Uhr nicht zurück. Fehlende, zukünftige oder unplausible Zeitangaben gelten als abgelaufen. Beispiel: Vollprüfung Montag 08:00 Uhr, Frist `168h`. Auch nach 100 Syncs ist die nächste Prüfung spätestens am folgenden Montag um 08:00 Uhr fällig.

1. **Früh starten.** Der lokale Dienst plant die Prüfung ohne `srv-front` anhand der verbleibenden Frist, Datenmenge und gemessenen Leserate mit Reserve. Die [Transfersteuerung](../../internal/transfer/scheduler.go) rechnet die tatsächlichen Lesezugriffe der jeweiligen I/O-Gruppe mit der niedrigen Priorität `Backup` an. Ein manueller Prüflauf verwendet denselben Weg. Kurzlebige Aufträge brauchen keinen zusätzlichen Lauf, wenn die Erstprüfung noch frisch ist.
2. **Genau einen Stand prüfen.** Den bestätigten Read-only-Stand für die Dauer des Lesens gegen Löschen sichern. Für dieselbe Migration die Prüfung zwischen zwei Runden mit der Bestätigung und dem Aufräumen koordinieren. Bei Bedarf einen periodischen Sync verschieben, statt jeden Scan durch den nächsten Sync zu verdrängen. Keine globale Sperre über den Lesedurchlauf halten. Vor dem atomaren Aktualisieren des Prüfbelegs Generation, UUID und Sollwert erneut abgleichen. Ein verspätetes Ergebnis darf keinen Nachfolger verjüngen.
3. **Frist durchsetzen.** Ab Erreichen der Frist weder eine neue inkrementelle Runde bestätigen noch den Gast stoppen. Die Quelle bleibt online, bis die ausstehende Vollprüfung erfolgreich ist. Vor dem Stopp muss die Restfrist auch die geschätzte Übergabe abdecken. Läuft sie dennoch im Stillstand ab, nicht ungeprüft veröffentlichen. Die Recovery-Regeln unten gelten. Ein abgebrochener Scan hinterlässt keinen Erfolg und startet nach Wiederanlauf von vorn.
4. **Fehler sichtbar machen.** Status und Ereignisse nennen letzte Vollprüfung, Fälligkeit, laufende Prüfung und Blockierungsgrund. Bei Abweichung den betroffenen Stand und davon abhängige ungeprüfte Nachfolger sperren. Keine automatische Neuberechnung des Sollwerts. Erst nach Klärung aus einer vertrauenswürdigen Quelle neu aufbauen.

#### Sicherheitsgrenze und Wiederanlauf

Die Annahme bleibt: Nur srv verwaltet die Disks, beide Hosts und ihre Kernel sind vertrauenswürdig. Btrfs-Datenprüfsummen und CoW müssen für die beteiligten Images aktiv sein. Keine Freigabe bei `NODATASUM`, `NOCOW` oder unklarer Herkunft. Nur der Runner darf die privaten Generationen schreiben. Eine UUID und ein momentan gesetztes Read-only-Flag allein beweisen keine durchgehende Unveränderlichkeit.

**Restrisiko:** Ein nach der letzten Vollprüfung unbemerkt beschädigter, unverändert übernommener Block wird beim Cutover nicht nochmals gelesen. Btrfs prüft ihn beim Lesen. Die Frist begrenzt das Alter des Nachweises, garantiert aber keine Entdeckung vor dem Boot. Wer diese Prüfung vor jedem Boot der migrierten VM braucht, behält den Vollmodus. Ein kompromittierter Host und eine falsche, aber konsistent gehashte Quellaufnahme liegen außerhalb dieser Garantie.

| Situation | Verhalten |
| --- | --- |
| Fehlende Fähigkeit oder unbrauchbare Basis vor dem Stopp | Bei der Aushandlung Vollmodus wählen. Im laufenden Job frische Vollrunde anfordern oder mit laufender Quelle abbrechen. Kein stiller Moduswechsel. |
| Vollständigkeit der Änderungsmenge nicht belegbar, Identität aber sicher | Im selben Indexformat vollständig prüfen, sofern die Kosten vorab zugelassen wurden. Bei knappem Budget vor dem Stopp ablehnen. Nach dem Stopp andernfalls im vorhandenen Recovery-Zustand bleiben. |
| Hashabweichung, falscher Parent, fremde UUID, Lesefehler oder beschädigter Beleg | Keine Bestätigung und kein Boot. Kandidat isolieren, letzten guten Stand behalten. Ein Vollscan darf keinen widersprüchlichen Sollwert durch einen neuen ersetzen. |
| Prozessabbruch, verlorene Antwort oder Neustart | Nur einen vollständig publizierten, exakt gebundenen Beleg idempotent zurückgeben. Bei verlorener Unveränderlichkeitsgarantie vor Import vollständig gegen den erwarteten Index prüfen. Startsperren bis zur eindeutigen Klärung erhalten. |

Index und Manifest vor Veröffentlichung in einem privaten Verzeichnis schreiben, Dateien und Verzeichnis synchronisieren, atomar umbenennen und Elternverzeichnis synchronisieren. Erst danach quittieren. `Pending`, `Confirmed`, `Retired` und die vorhandenen Empfangsbelege bleiben die einzigen Zustandsquellen. Kein separates Indexjournal. Beim Aufräumen Index und Objekt gemeinsam behandeln. Den Parent bis zur dauerhaften Bestätigung und zum Ende aller Leser halten.

#### Lokale Backups verwenden denselben Index, aber eigene Parents

[captureLocalLVs und applyLVRange](../../internal/provision/lv_backup.go) liefern die Änderungen einschließlich gelochter Bereiche. Für einen nachweislich identischen Reflink-Parent nur betroffene Blöcke aus dem versiegelten Backup-Image neu lesen. Ohne sichere Bereichsliste, bei neuen Datei-Images oder nach Resize einen vollständigen Index erzeugen. Die Entscheidung über Thin-Tracking pro Pool bleibt erhalten.

Jedes neue Backup enthält für jede gesicherte Disk eine **vollständige eigene Hashliste** und den zugehörigen Gesamtwert im versionierten [Backup-Manifest](../../internal/provision/backup.go). Backup-ID, VM, Generation, Disk, Größe und UUID des versiegelten Baums binden. Die Liste vor dem bestehenden atomaren Rename mitschreiben, erst danach `ConfirmBackup`. Löschen sämtlicher Vorgänger muss erlaubt bleiben. Ein defekter Index eines neuen Backups darf nicht als altes Format durchgehen. Alte Backups bleiben über ihren bisherigen Leser wiederherstellbar.

Auch lokale Backup-Generationen erben das Prüfalter bei Übernahme unveränderter Blöcke. Jede aufbewahrte Sicherung hat einen eigenen Prüfbeleg. Eine Prüfung des neuesten Backups verlängert keine ältere Sicherung. Ist die Basis überfällig, vor der Wiederverwendung prüfen oder ein unabhängiges Vollbackup aus der gültigen Quelle erstellen. Bei Restore und expliziter Backup-Prüfung unabhängig vom Alter alle Blöcke gegen den Index prüfen, möglichst während ohnehin notwendiger Kopien. Ein Reflink allein verifiziert keine Nutzdaten.

Migration, lokale Backups und Offsite teilen weder Referenzen noch Bestätigungen. [Offsite](../../internal/offsite/chunks.go) und [portable Blockstreams](../../internal/provision/migration_block.go) verwenden bereits 1-MiB-desync-Chunks. Deren IDs, Deduplizierung und Drahtformate bleiben unverändert. Hier nur Bereichsprüfung und Testfälle wiederverwenden, keine stillschweigende Konvertierung.

#### Implementierungsreihenfolge und Freigabekriterien

| Schritt | Umsetzung und Abnahme |
| --- | --- |
| 1. Messung und Machbarkeit | Den großen Clusterlauf reproduzierbar machen, mit eigenem SSH-Zeitlimit nur im Benchmark. Lokalen Btrfs-Vergleich auf den unterstützten Kerneln und `btrfs-progs` testen. Lokale Streambytes, CPU, I/O und Vergleichszeit erfassen. Bei unvollständiger Abdeckung oder Vollkopie als Regelfall bleibt der schnelle Pfad aus. |
| 2. Index und Referenztests | Vollständige Neuberechnung unabhängig mit dem inkrementellen Ergebnis vergleichen. Fuzzfälle für `4 MiB ± 1`, Disk-Grenzen, 512-Byte-Enden, Löcher, Nullschreiben, Clone, Truncate mit erneutem Wachstum, vertauschte Blöcke, Überlauf, Padding und beschädigte Listen. Speicher und Laufzeit auch für 1-TiB-Indizes messen. |
| 3. Parallel zur Vollprüfung | Auf beiden Hosts Index und lokale Änderungsmenge zusätzlich zur bisherigen Prüfung erzeugen. Jede Generation gegen einen frisch berechneten Index prüfen. Absichtlich eine Änderung am Sender auslassen und am Ziel außerhalb gemeldeter Bereiche schreiben. Beide Fehler müssen vor Veröffentlichung auffallen. Decoder mit abgeschnittenen, unbekannten und übergroßen Befehlen testen. |
| 4. Folgerunden und Recovery | Manuelle und periodische Syncs, Commit-Runde und Cutover mit demselben inkrementellen Verfahren testen. `TestMigrationStateMachine`, Mutation Audit und `cluster` um Prozessende vor und nach Sync, Rename, Bestätigung, Clone und Cleanup erweitern. Zweimal wiederanlaufen lassen. Alte Peers, falsche Belege, Druck im Thin-Pool und fehlendes Budget prüfen. Niemals zwei Startberechtigungen. |
| 5. Backup und Restore | `TestVolumeStateMachine`, `lifecycle` und `backup` erweitern. Nach paralleler Migration alle älteren Backups löschen und den neuesten Stand unabhängig wiederherstellen. Beschädigung in einem übernommenen Block muss die Vollprüfung stoppen. Bestehende Offsite- und Altformat-Restores mitprüfen. |
| 6. Hintergrundprüfung | Mit kontrollierter Uhr unmittelbar vor, genau bei und nach Ablauf prüfen. Unterschiedliche Poolfristen, nur auf dem Ziel abgelaufene Basis, Uhrsprung, Neustart, konkurrierenden Sync, verspäteten Prüfer, Löschung und I/O-Drosselung testen. Abbruch und Hashfehler dürfen das Prüfalter nie zurücksetzen. |
| 7. Langzeittest und Freigabe | Mindestens 100 aufeinanderfolgende inkrementelle Generationen mit zufälligen Writes, Discards, Löchern, Abbrüchen und Neustarts erzeugen. Nach jeder Bestätigung unabhängig vollständig vergleichen, ohne dem System einen frischen Prüfbeleg zu geben. Nachweisen, dass im Normalpfad kein versteckter Vollscan läuft. Go-Tests, Race Detector, Mutation Audit und die Storage-Matrix aus 5.5 ausführen. Rückweg: neue Jobs im Vollmodus anlegen, laufende Jobs abschließen oder kontrolliert abbrechen. Vor Downgrade Lesbarkeit neuer Backups sicherstellen. |

**Leistungsziel im Firecracker-Test erreicht:** Bei 8 GiB dünn belegtem Thin-LV sank die mediane HTTP-Unterbrechung von 40,663 s auf 5,669 s (Ziel: unter 8 s). Der [Clustertest](../reference/testing.md) wechselte fünfmal zwischen Vollprüfung und inkrementeller Prüfung. Beide Varianten nutzten ein 80-MiB-Btrfs-Rootfs, keinen Backup-Slot, 250 ms Schreibpause, zwei Live-Runden, 8 MiB/s und ein Btrfs-Ziel.

| Modus | HTTP-Unterbrechung, alle fünf Läufe in Sekunden | Gesamtdauer, Median |
| --- | --- | ---: |
| `full` | 39,028 · 42,450 · 40,348 · 40,663 · 42,291 | 130,581 s |
| `incremental` | 5,904 · 5,669 · 5,422 · 5,655 · 5,812 | 93,568 s |

Das Ziel las für die Indexprüfung der zweiten Live-Runde 44 bis 52 MiB statt 8272 MiB. Der lokale Vergleich dauerte 34 bis 53 ms. Die erste Vollprüfung bleibt Teil der Gesamtdauer. Die Messung gilt für kleine Änderungen, nicht für dicht belegte Volumes, hohe Änderungsraten oder LV-Ziele. Für P95 mindestens 20 Läufe einplanen. Der separate Korrektheitslauf vergleicht die Daten vor dem Boot.

Die [Downtime-Schätzung](../../internal/provision/precopy.go) darf erst nach einer erfolgreichen Messung des schnellen Pfads dessen Kosten ansetzen. Dazu vor dem Stopp den lokalen Vergleich und die Blockprüfung in einer Live-Runde zusätzlich zeitlich erfassen. Anzahl betroffener Blöcke, Indexlauf, lokaler Sendestream, Netzwerk, Import und Ziel-Readback getrennt ausweisen. Keine Durchsatzprognose allein aus wenigen übertragenen Bytes. Bei unbekannten Kosten konservativ kalkulieren oder den Stopp verweigern. Den festen Sicherheitsaufschlag nicht absenken, um das Leistungsziel zu erreichen.

### 5.7. Sparse-Packs nach Schreibbedarf zulassen (geplant)

**Ziel:** Eine dünn belegte VM soll Live-Runden auch dann starten können, wenn der Migrationsspeicher keine zwei vollen Kopien aufnehmen kann. Standardmäßig bleibt die VM ohne belastbare Obergrenze für die letzte Runde an (A). Variante C erlaubt nach ausdrücklicher Wahl einen Versuch mit kleinerem Budget und lokalem Rückweg bis zur Importfreigabe.

Heute prüft [packSpace](../../internal/vmrunner/migration_index.go) auf der Quelle zunächst zweimal die logische Satzgröße, danach einmal. Der [Empfänger](../../internal/vmrunner/migration_disk.go) prüft für ein neues Objekt einmal dessen Größe. Hinzu kommen ggf. zwei Indizes und die [Laufzeitreserve](../../internal/storage/disk_space.go) von 1 GiB. Diese Prüfungen belegen keinen Platz. Das Pack selbst belegt beim ersten Schreiben nur die von null verschiedenen Vergleichsbereiche. Folgerunden teilen unveränderte Extents mit dem Parent.

Beispiel: 620 GiB logisch, 84 GiB zusammenhängende Daten, 400 GiB frei auf jedem Host. Heute scheitert bereits die erste Prüfung an 1.240 GiB auf der Quelle. Mit 5.7 sollen zwei kleine Live-Runden passen. **Der Commit kann trotzdem scheitern**, wenn für den letzten Schreibvorgang weiterhin 620 GiB anzusetzen sind. Schon bei `prepare` getrennt ausweisen, ob Live-Sync und Cutover mit dem aktuellen Platz möglich wären. Die 84 GiB sind ein Rechenbeispiel, kein Messwert.

#### Bedarf pro Runde und Dateisystem bestimmen

| Quelle | Erste Runde | Folgerunden |
| --- | --- | --- |
| LVM Thin | Gemappte logische Bereiche des fixierten Snapshots zählen. Keine Pool-Prozentwerte als Belegung einer Disk verwenden. | Kandidaten aus `thin_delta` samt verworfenen Bereichen gegen den bestätigten Parent zählen. Die bestehende Auswertung nur einmal ausführen. |
| Btrfs-Datei | Am stabilen Reflink mit `SEEK_DATA`/`SEEK_HOLE` Datenbereiche ermitteln. | Beim bestehenden Vergleich die tatsächlich geänderten Bereiche zählen. Die Belegung der neuen Datei allein übersieht gelöschte Daten. |
| LVM Thick | Ohne Belegungskarte mit der logischen Größe planen, im Live-Pfad fensterweise prüfen. | Den vollständigen Vergleich beibehalten und nur abweichende Bereiche berechnen. |

Die Schätzung dient der Voranzeige. Kein zusätzlicher Vollscan, keine Liste pro 4-KiB-Block. Bereiche je Disk auf die tatsächlichen Schreibgrenzen des [Pack-Schreibers](../../internal/vmrunner/migration_set.go) erweitern (derzeit bis 128 KiB), am Disk-Ende abschneiden und Überschneidungen nur einmal zählen. Ein verteilter 4-KiB-Workload kann fast das ganze Pack betreffen. Weder `df` im Gast noch `st_blocks`, Kompression oder erwartete Freigaben liefern eine Obergrenze. Bei unbekannter Belegung konservativ rechnen. Bei falscher Snapshot-Identität, ungültigen Grenzen oder Überlauf abbrechen.

Quelle und Ziel rechnen lokal. Pro Dateisystem die gleichzeitig noch ausstehenden Schreibvorgänge addieren: Kandidat, Index und temporäre Indexdatei, Metadatenreserve, ggf. Importkopie und weitere Offline-Daten. Unterschiedliche Pfade auf demselben Btrfs teilen ein Budget. Einen vorhandenen Parent berücksichtigt der gemessene freie Platz bereits. Seine Löschung erst nach tatsächlich gemessener Freigabe anrechnen. VG-Extents, Thin-Daten und Thin-Metadaten sowie die [Snapshot-Prüfungen](../../internal/vmrunner/migration_lv.go) bleiben eigene Bedingungen. Ein sparsames Pack reduziert keine Reserve für das spätere Ziel-LV.

#### Schreiben und Empfang begrenzen

1. **Quelle.** Das Fensterverfahren aus [lv_backup.go](../../internal/provision/lv_backup.go) in `internal/storage` gemeinsam nutzen. Unter der bestehenden Schreibsperre vor jedem begrenzten Fenster freien Platz für Reserve, offene Nebenkosten und das nächste Fenster prüfen. Bei knappem Platz bis auf einen Schreibbereich verkleinern. Ausstehende gepufferte Writes weiter anrechnen, bis sie synchronisiert sind. Vor Indexaufbau und Veröffentlichung erneut prüfen. Keine Sperre über SSH hinweg zwischen Hosts verschachteln.
2. **Nullbereiche.** Nur vollständig genullte, zuvor belegte Bereiche im privaten Kandidaten mit `PUNCH_HOLE|KEEP_SIZE` lochen. Nur ausgerichtete Innenbereiche lochen, Randbytes explizit nullen. Bei fehlender Unterstützung budgetiert Nullen schreiben, bei I/O- oder Platzfehler abbrechen. Änderungen in beiden Fällen für 5.6 erfassen. Keine Disk-Grenze überschreiten, keine bereits bestätigte Generation ändern.
3. **Ziel.** `btrfs receive` schreibt selbst. Ein Timer oder ein Limit für SSH-Bytes begrenzt seine Allokationen nicht. Den [Stream-Decoder](../../internal/coldstore/delta.go) für den tatsächlich ausgehandelten Sendemodus vor dem Empfang wiederverwenden. Vollständige Kommandos prüfen und nur budgetierte Operationen an den privaten Receiver weiterreichen. Geschriebene Nullbytes mitrechnen: Protokoll 1 kann Löcher als Writes übertragen. Klone nur bei nachgewiesenem Sharing günstiger ansetzen. Auch bereits weitergereichte, noch nicht verbuchte Arbeit zählt. Ohne verlässliche Rückmeldung des Receivers das kumulierte Budget bis zum erfolgreichen Abschluss nicht zurücksetzen. Bei unbekanntem Format vor Beginn die volle Prüfung wählen, bei unerwartetem Kommando im begrenzten Modus abbrechen. Keine temporäre Streamdatei.
4. **Grenzen.** Senderangaben dürfen die lokale Prüfung nie lockern. Die unabhängige Prüfung des fertigen Ziel-Packs aus 5.6 bleibt Pflicht. Die 1 GiB bleiben unangetastet im Rechenmodell. Btrfs-Metadaten, Quoten und fremde Schreiber können trotzdem `ENOSPC` oder `EDQUOT` auslösen. Metadatenpuffer unter Fragmentierung und parallelen Backups messen und vor Freigabe festlegen. Bei unbekanntem verfügbarem Platz keine Freigabe.

#### Standardpfad A und gemeinsame Sicherheitsregeln

- Nach der frischen Commit-Runde auf beiden Hosts unter den jeweiligen lokalen Sperren neu prüfen. Für jede noch beschreibbare Disk die volle logische Größe als mögliche Änderung ansetzen, sofern keine technisch erzwungene kleinere Grenze besteht. Letzte Delta-Größe, aktuelle Thin-Belegung und durchschnittliche Schreibrate reichen nicht. Konkurrierende srv-Aufträge dürfen zugesagte Restbudgets nicht doppelt nutzen. Bei fehlender Koordination den bisherigen konservativen Pfad beibehalten. Downtime-Budget, Prüfalter und Besitzerwechsel bleiben unverändert.
- Bei Platzmangel vor dem Stopp die Runde abbrechen, Receiver beenden und abwarten. Nur eindeutig zugeordnete Kandidaten über `Pending` bereinigen. Bestätigten Parent, Prüfbelege und benötigte Thin-Referenzen erhalten. Nach Neustart erst Belege abgleichen, dann neu messen. Keine alte Platzzusage übernehmen. Bei A gelten nach dem Stopp die Startsperren aus 5.3 ohne automatischen Rückstart.
- Status pro Host und Runde: logische Größe, Schätzwert und Herkunft, gezählte Writes und gelochte Bytes, niedrigster gemessener Freiraum, Reserve und konkreter Ablehnungsgrund. Keine Gleichsetzung von Schreibbytes mit physischer Belegung. Alte Peers und bestehende Jobs behalten die volle Platzprüfung. Der reine Btrfs-Snapshot-Pfad ohne Pack bleibt unverändert. Keine Änderung am Backupformat oder Abhängigkeit von `srv-front`.

#### Variante C: direkt von der Live-Runde zum sauberen Shutdown

**Der Gast läuft bis zum regulären Shutdown weiter.** Die frische Commit-Runde aus 5.4 liefert die Messwerte für die Platz- und Zeitprüfung. Eine zusätzliche Firecracker-Pause entfällt, weil der Gast beim Herunterfahren noch Daten schreiben kann. Der Betreiber wählt C beim manuellen Commit und akzeptiert damit einen möglichen lokalen Neustart. Kein automatischer Wechsel von A zu C, keine periodische Wiederholung und keine stille Cold Migration.

Vor dem Stopp prüfen beide Hosts die bestätigte Generation, Prüfalter, Zielzuordnung, Start-ID und Downtime-Budget. C erfordert eine laufende VM mit Pack und zwei Runner, die den Empfang begrenzen und den Import bis zur Freigabe sperren können, auch ohne `srv-front`. Jeder Host zieht vom freien Platz Reserven, konkurrierende Zusagen, Index, Import und lokalen Wiederanlauf ab. Fehlen aktuelle Messwerte oder passt der erwartete Schreibbedarf der letzten Runde nicht ins verbleibende lokale Budget, läuft die VM weiter.

Das Budget begrenzt die Pack-Schreiber, nicht den Gast. **Erst nach dem Shutdown steht das finale Delta fest.** Die Quelle erfasst alle Disks erneut gegen den bestätigten Parent, einschließlich neuer Mappings und Löcher. Bei Platzmangel, Prüffehler oder fehlendem Zielbeleg vor der Freigabe bleibt der lokale Rückweg offen. Niemals einen älteren Snapshot zurückspielen: Das würde bestätigte Schreibvorgänge aus dem Shutdown verlieren.

| Zustand im Quelljournal | Aktion und nächster Schritt |
| --- | --- |
| `stopping` | Unter Instanzsperre Startsperre und Stoppabsicht atomar speichern, dann sauber herunterfahren. Erst nach bestätigtem Prozessende zu `sealed` wechseln. Bei unklarem Ausgang den Stopp klären, keinen zweiten Gast starten. |
| `sealed` | Finalen Satz erstellen, am Ziel privat empfangen, synchronisieren und nach 5.6 prüfen. Erst nach bestätigter Identität, Vollständigkeit und Importkapazität zu `released` wechseln. Bei Abbruch oder Fehler stattdessen `returning` wählen. |
| `returning` | Import für diesen Versuch dauerhaft ausschließen. Aus den lokalen Originaldisks neu starten, sobald die unten genannten Bedingungen erfüllt sind. |
| `released` | Den lokalen Rückweg vor dem ersten Versand der Importfreigabe dauerhaft sperren. Das Ziel darf jetzt importieren und erst nach bestätigtem Besitzerwechsel starten. |

#### Der Rückweg braucht eine eindeutige Importgrenze

Die heutigen Schritte `preparing` und `prepared` in [prepareMigration](../../internal/provision/migration.go) reichen dafür allein nicht aus. Für C die Übergänge im [Migrationsjournal](../../internal/store/migration.go) mit bedingten Updates abbilden. `sealed` darf insbesondere nicht als `prepared` über die bisherigen [Export- und Importbefehle](../../internal/service/migration.go) erreichbar sein. Runner-Belege dokumentieren die lokalen Aktionen, das Quelljournal entscheidet zwischen Freigabe und Rückweg.

- Jeden Versuch an neue Versuchs-ID, Quell- und Zielhost, VM-Inkarnation, Start-ID, Auftrag, bestätigten Parent und Layout binden. Die Freigabe zusätzlich an die geprüfte finale Generation und ihren Digest binden. Nur der authentisierte Quellhost kann sie ausstellen. Das Ziel hält bis dahin ausschließlich private, nicht importierbare Objekte. Kein Start, kein regulärer Import über einen alternativen Aufruf, keine Freigabe durch Timeout oder einen Empfangsbeleg. Alte Protokollpfade dürfen die Sperre nicht umgehen.
- `released` und `returning` schließen sich durch einen atomaren Zustandswechsel aus. Nur der Gewinner darf die jeweilige Aktion auslösen. Vor dem Quellneustart `returning` dauerhaft setzen, weitere Freigaben für diesen Versuch ausschließen und laufende lokale Schreibvorgänge beenden. Bei nicht nachweisbarer Journalposition gesperrt bleiben. Ein abgebrochener Versuch bleibt gegen verspätete RPCs gesperrt, auch nach Cleanup und einem neuen Versuch mit demselben Parent.
- Nach bestätigtem Stopp nur bei zuvor laufender VM, unverändertem Startwunsch, eindeutig lokalen intakten Originaldisks und erfolgreicher Ressourcenprüfung neu booten. Die Sperre erlaubt ausschließlich diesen gebundenen Wiederanlauf. Dessen Start-ID vor dem Start vermerken und bei Wiederholung abgleichen. Bei fehlgeschlagenem Boot lokal gesperrt und reparierbar bleiben. Nach erfolgreichem Neustart alte Pre-Copy-Bindung nicht weiterverwenden. Der Betreiber sieht ausdrücklich **ohne Stopp abgebrochen**, **lokal neu gestartet** oder **gesperrt, Klärung nötig**.
- Ab `released` gilt ausschließlich der bisherige Wiederanlauf mit Importbeleg und gegebenenfalls `--confirm-destination-destroyed`. Ein nicht erreichbares Ziel ist kein Nachweis für einen fehlenden Import. Downgrade mit offener C-Phase verhindern. Beim Abschalten von C nur neue Versuche sperren und laufende nach ihrem Journal abschließen.

#### Umsetzung und Freigabe

1. Zuerst die neuen Werte neben der alten Entscheidung protokollieren. Dann Hole-Punching und Schreibfenster auf der Quelle testen, anschließend den begrenzten Empfang. Erst nach erfolgreichem Vergleich auf beiden Hosts die kleinere Live-Prüfung für neue kompatible Aufträge zulassen. Rückweg: volle Prüfung für neue Aufträge, bestehende Generationen bleiben lesbar.
2. Go-Tests und Mutation Audit: ein Byte unter, genau auf und über der Grenze, Überlauf, fehlende Extent-Auskunft, letzte Teilblöcke, überlappende Bereiche, Discard, nicht unterstütztes Lochen, Nullwrites im Stream, verzögerte Allokation und zwei Jobs auf demselben Dateisystem. Fehler bei Write, Sync, Receive und Indexveröffentlichung erzwingen. `TestMigrationStateMachine` um doppelte Recovery vor und nach der Bestätigung erweitern.
3. Im Firecracker-Cluster 100 GiB Thin mit wenig Daten und weniger als 100 GiB freiem Staging je Host testen. Zwei erfolgreiche Live-Runden und einen abgelehnten Commit bei weiter erreichbarer Quelle nachweisen. Danach mit genügend Platz vollständig migrieren. Dichte Kontrolle, verstreute 4-KiB-Writes, große Discards, gemischte Disks, konkurrierendes Backup, knappe Metadaten und Abbruch auf jeder Seite einschließen. Nach jeder Runde unabhängig vollständig vergleichen. Kein falscher Beleg, kein verlorener Parent, nie zwei Startberechtigungen.
4. C zuerst mit gesperrtem Import und konkurrierenden Übergängen `returning`/`released` testen, dann den lokalen Neustart freischalten. In `TestMigrationStateMachine` Prozessende vor und nach jeder Journaländerung und jedem externen Effekt erzwingen. Verlorene Stopp- und Freigabeantworten, verspätete Freigabe, alte Peers, direkte Befehle, doppelten Commit, konkurrierenden Abbruch und zweimalige Recovery prüfen. Keine Folge darf für denselben Versuch lokalen Neustart und Import zulassen.
5. Dasselbe knappe 100-GiB-Setup mit C wiederholen. Bis zum Shutdown darf kein Pause-RPC erfolgen. Bei abgelehnter Vorprüfung müssen Gast-Boot-ID und laufender Testprozess erhalten bleiben. Bei Erfolg muss ein erst im Shutdown synchron geschriebener Marker am Ziel lesbar sein. Beim Überschreiten des Budgets durch Shutdown-Writes muss der Marker nach lokalem Neustart mit neuer Boot-ID erhalten sein. Nach verlorener Freigabeantwort muss die Quelle aus bleiben. Mit und ohne `srv-front` testen. HTTP-Unterbrechung bei erfolgreicher Migration und bei lokalem Wiederanlauf getrennt messen.
6. Die Matrix aus 5.5, 100 Btrfs-Generationen, Backup/Restore, Go-Tests, Race Detector und Mutation Audit ausführen. Vorher/nachher pro Host die Spitzenbelegung auf isoliertem Dateisystem, Streambytes, I/O, Gesamtzeit und HTTP-Unterbrechung messen. Den 8-GiB-Lauf aus 5.6 wiederholen. Keine Freigabe bei zusätzlichem Vollscan in Thin-Folgerunden, geschwächtem Standardpfad oder ungeklärter Startberechtigung.

### 5.8. Offsite-Backups folgen der VM

[Aktivierung und Rückweg](../tasks/offsite-backups.md#schedule-backups-and-retention): Die Automatik und das Schreiben von v2-Generationen sind getrennt und standardmäßig aus. Der Store erhält seine Kennung erst durch `backup init`. Bestehende Sicherungen bleiben unverändert.

**Ziel:** Eine Datenbank-VM zieht von A nach B um. B setzt ihren Sicherungsplan fort. Fällt B aus, kann C eine beliebige aufbewahrte Generation von A oder B ohne deren lokale Daten wiederherstellen. C braucht dafür einen vorbereiteten srv-Host, passende Boot-Images, die Store-Konfiguration und separat gesicherte Schlüssel. Orbs sind kurzlebig und bleiben ausgeschlossen. Es gibt weder ein Hostarchiv noch eine Sicherung von RAM oder der gesamten srv-Datenbank.

Der [alte Timer](../../contrib/backup/srv-offsite.sh) arbeitet eine feste VM-Liste ab, testet jede Sicherung und wendet dieselbe Frist auf den Store an. Der [Planer](../../internal/service/backup_schedule.go) nutzt die vorhandenen [Offsite-Jobs](../../internal/service/offsite.go) direkt am Backend, ohne `srv-front`. Er gruppiert die Wartung je Store und wertet die Fristen je Sicherungsreihe aus. So bleibt die Historie zusammen, obwohl der [Import](../../internal/provision/backup.go) bei einer Migration eine neue lokale ID vergibt.

#### 5.8.1. Sicherungsreihe und lokale Instanz trennen

- Eine dauerhafte Backup-ID für die **Reihe** von der ID jeder Generation und der lokalen Instanz-ID unterscheiden. Für bestehende VMs die bisherige Instanz-UUID als erste Reihen-ID verwenden. Alte Manifeste ohne Reihen-ID behalten ihre bisherige Zuordnung. Historische Umzüge niemals anhand des Namens zusammenführen.
- Nur eine bestätigte, authentisierte Migration übernimmt Reihe und Richtlinienzuordnung. Die lokale Instanz behält ihre eigene neue UUID für Startsperren, Geräte und Löschbelege. Klon, gewöhnlicher Import, Neuaufbau unter gleichem Namen und Restore als neue VM beginnen eigene Reihen. Ein künftiger HA-Wechsel braucht denselben eindeutigen Eigentumsnachweis wie eine Migration.
- Startet A eine Sicherung vor dem Wechsel, muss sie vor der Übergabe fertig sein oder abbrechen. Bei ungeklärter Zuständigkeit plant keiner der Hosts neue Läufe. Bei lokalem Rückstart vor Freigabe bleibt A zuständig. B prüft nach Übernahme die letzte veröffentlichte Generation im gemeinsamen Store. Ohne lokale Thin-Referenz liest B einmal vollständig, auch wenn alle Chunks bereits im Store liegen.
- Store-Alias und Richtlinienname dürfen mitwandern, Zugangsdaten und lokale Gerätebindungen nie. Ziel und Quelle müssen denselben Store und dieselbe Richtlinie nachweisen. Eine unbekannte Zuordnung blockiert die automatische Übernahme und meldet die Lücke vor dem Cutover. Kein stiller Wechsel auf einen anderen Store oder eine kürzere Frist.

#### 5.8.2. Zeitplan und Aufbewahrung pro VM

Der Administrator aktiviert die Automatik je Backend. Eine Standardrichtlinie erfasst alle normalen VMs, Abweichungen können eine andere Richtlinie wählen oder die VM explizit ausschließen. Beispiel: täglich sichern, 30 Tage aufbewahren, wöchentlich wiederherstellen. Der Planer ermittelt die VMs aus dem Bestand und nutzt den vorhandenen Jobpfad, die Transferlimits und die Priorität für automatische Backups. Kein zweiter Zeitgeber neben dem bisherigen Shell-Timer: vor der Aktivierung umstellen.

| Situation | Verhalten |
| --- | --- |
| Dienstneustart, verpasster Termin oder verlorene Antwort | Pro Reihe und Termin höchstens eine Generation veröffentlichen. Unter der Store-Sperre nachsehen, bevor ein Job wiederholt wird. Nur den letzten fälligen Termin nachholen. |
| Abgehängte Disk, RAW, `offline`, `exclude`, Freeze oder Dump | Bestehende [Volume-Regeln](../tasks/volumes.md) beachten. Kein automatischer Stopp, kein stiller Ausschluss, kein unbemerkter Verzicht auf Freeze oder Dump. Einen blockierten Lauf mit Grund melden. |
| Cold Root, gespeicherter RAM oder laufender Eigentümerwechsel | Keine automatische Hydrierung, kein Verwerfen von RAM. Bei fehlender sicherer Aufnahme zurückstellen und das Alter der letzten Sicherung sichtbar machen. |
| Aufbewahrungsfrist erreicht | Frist je Reihe auswerten. Fehlende oder widersprüchliche Regeln bedeuten behalten. Der alte pauschale Timer darf keine individuellen Fristen verkürzen. `purge` bleibt eine getrennte, explizite Admin-Aktion. |

Beim Aufräumen unter derselben Store-Sperre alle Reihen inventarisieren. Erst nach vollständiger Prüfung des Ersatzes ältere Generationen entfernen. Die letzte brauchbare Generation bleibt erhalten. Bei überfälligem oder fehlgeschlagenem Restore-Test keine automatische Löschung für diese Reihe. Gemeinsam genutzte Objekte erst löschen, wenn kein verbleibendes Manifest darauf verweist. Eine unvollständige Inventur stoppt die gesamte Bereinigung. Vorschau und tatsächliche Löschung verwenden dieselbe Entscheidung.

#### 5.8.3. Thin-Deltas ohne Abhängigkeit von älteren Backups

1. Beim ersten Lauf alle eingeschlossenen Disks aus der [bestehenden Aufnahme](../../internal/provision/offsite.go) lesen. Pro Thin-Disk und Store eine eigene schreibgeschützte Referenz an lokale LV-Identität, Pool, Größe, Reihe und veröffentlichte Generation binden. Lokale Backups und Migration behalten eigene Referenzen und Bestätigungen. Pool-Druck und deaktiviertes Tracking erlauben den Verzicht auf die Referenz.
2. Bei Folgeläufen `thin_delta` auf dem bestätigten und dem neuen fixierten Stand ausführen. Änderungen und Discards mit der Bereichslogik aus [Phase 5.6](../../internal/diskhash/diskhash.go) auf 4-MiB-Prüfblöcke erweitern, Überlappungen zusammenfassen und den letzten Block begrenzen. Die betroffenen Blöcke einmal lesen, daraus die [1-MiB-desync-Chunks](../../internal/offsite/chunks.go) bilden. Löcher als Nullinhalt abbilden. Unveränderte Einträge ausschließlich aus geprüften Indizes übernehmen. Kein lokales Vollimage und kein zusätzlicher Vollscan im normalen Folgelauf.
3. Jede Generation enthält einen vollständigen eigenen Chunk-Index und Prüfindex. Nur fehlende Objekte hochladen. Vor Veröffentlichung referenzierte Objekte auf Vorhandensein prüfen. Das bisherige SHA-256 über alle Diskbytes lässt sich aus einzelnen Blockhashes nicht fortschreiben. Deshalb für den inkrementellen Pfad ein versioniertes Manifest mit gebundenem Index-Digest vorsehen. Alte Generationen weiterhin nach ihrem bisherigen Verfahren prüfen. Einen beschädigten neuen Index nie als altes Format interpretieren.
4. Manifest zuletzt veröffentlichen, zurücklesen und erst dann die neue lokale Referenz bestätigen. Nach einem Abbruch erst den Store abgleichen. Ohne gültigen Beleg die alte Referenz behalten oder vollständig neu lesen. Bei geänderter Geometrie, fehlendem Parent, abgelaufenem Prüfalter oder unbrauchbarem Delta aus sicherer Quelle vollständig sichern. Bei unklarer Geräteidentität abbrechen. Btrfs, Thick und RAW behalten ihre bisherigen Aufnahmewege.
5. Das Prüfalter unveränderter Bereiche erben. Jeder Restore und jede explizite Vollprüfung liest und prüft alle Nutzdaten. Den [Restore-Test](../../internal/offsite/store.go) separat terminieren: Er schreibt jede Disk temporär und liest sie zurück. Diese Kosten sowie die Vollprüfung vor dem Löschen getrennt vom inkrementellen Upload messen. Ein erfolgreicher Upload ersetzt keinen Restore-Test.

#### 5.8.4. Abnahme vor DRBD

- Zuerst Leser und Bereinigung für beide Manifestversionen ausrollen. Alte Writer und alte Bereinigungsjobs vom betroffenen Store ausschließen, bevor die neuen Regeln aktiv werden. Den Formatwechsel vor Umsetzung separat freigeben. Rückweg: Planung und Delta-Schreiben abschalten, vollständige VM-Backups zulassen, kompatible Leser für bestehende Generationen behalten. Keine automatische Umschreibung bestehender Stores.
- [Hegel](../../internal/offsite/gc_hegel_test.go) und Mutationstests um zwei Hosts, Namenswiederverwendung, verschiedene Fristen, gemeinsam genutzte Chunks, konkurrierendes Vacuum, fehlende Objekte und Abbruch vor und nach Veröffentlichung erweitern. Recovery zweimal ausführen. Kein doppelter Termin, keine gelöschte letzte Sicherung und keine fremde Reihe im Restore.
- `backup`, `lifecycle` und `cluster` mit SSH, S3 und Verzeichnis prüfen. A sichern, nach B migrieren, dort sichern, auf leerem C aus beiden Generationen wiederherstellen. Danach alle erlaubten Vorgänger entfernen und die neueste Sicherung erneut booten. Root- und Volume-Marker sowie Datenbank-Dump separat prüfen. Für den Boot-Test ein isoliertes Netz verwenden. Der normale `restore-test` startet keinen Gast.
- 100 GiB Thin mit unverändertem Inhalt, verstreuten 4-KiB-Schreibvorgängen und Discards gegen einen unabhängigen vollständigen Vergleich messen. Quell-Lesebytes, neue Upload-Bytes, temporären Platz, Prüfaufwand und Laufzeit getrennt ausweisen. Im gültigen Folgelauf dürfen die Nutzdaten-Lesebytes nur mit betroffenen Prüfblöcken wachsen. Vollrückfälle mit Ursache sowie letzte erfolgreiche Sicherung, Restore-Test und nächsten Termin pro VM anzeigen.

Der [Clustertest](../../test/qemu/cluster.py) verwendet zwei echte Stundenfenster, indem er die Gastuhren vorstellt. B übernimmt den Termin von A ohne zweite Veröffentlichung. Im nächsten Fenster liest B zunächst beide Thin-Disks vollständig (80 MiB Root und 16 MiB Daten). Danach liest die unveränderte Aufnahme ohne Dump 0 B, mit Test-Dump nur dessen 9 B. Als Recovery-Host dient A mit leerem VM-Bestand, frischer SQLite-Datenbank je Versuch und gesperrter Gastweiterleitung. Der Test vergleicht die Disk-Hashes, prüft den Dump und bootet die wiederhergestellte VM auch nach dem Entfernen der Generation von A.

#### 5.8.5. Messung mit 100 GiB Thin

Der [Lifecycle-Test](../../internal/provision/offsite_lifecycle_qemu_test.go) sicherte eine gestoppte VM mit 32 MiB Root und einem fast leeren 100-GiB-Thin-Volume in ein lokales Verzeichnis. Jede Zeile ist ein einzelner Lauf. Die beiden rechten Spalten messen separate Prüfungen außerhalb der Aufnahme. Der Test las beide LVs direkt und verglich ihre SHA-256-Werte mit den vollständig rekonstruierten Daten.

| Aufnahme | Quelldaten gelesen | Neue Chunkdaten | Dauer | Vollvergleich Quelle | Restore in Prüfstream |
| --- | ---: | ---: | ---: | ---: | ---: |
| Erste Generation | 100 GiB + 32 MiB | 2.868.787 B | 522,356 s | 123,892 s | 183,315 s |
| Unverändert | 0 B | 0 B | 3,504 s | 127,214 s | 168,055 s |
| 4 × 4 KiB in drei Prüfblöcken | 12 MiB | 499 B | 3,083 s | 136,591 s | 148,269 s |
| Zwei Discards | 8 MiB | 0 B | 3,543 s | 130,959 s | 156,392 s |

Alle vier Vergleiche stimmten überein. Die Btrfs-Stichproben zeigten bei der Aufnahme keinen temporären Mehrverbrauch über Anfangs- und Endstand hinaus. Sie erfassen keine kurzen Spitzen oder zurückgehaltenen Thin-Blöcke. Die Testmuster sind stark komprimierbar. Die Chunkzahlen enthalten weder Indizes noch Protokollkosten und sagen wenig über Datenbanktraffic aus. Der reguläre Restore-Test braucht zusätzlich Platz für die größte Disk und liest die temporäre Datei zurück.

### 5.9. Ein Offsite-Schreibpfad für alle VM-Disks

**Umsetzung im Arbeitsbaum.** Der Store verarbeitet Disk-ID, Größe und geordnete Bytebereiche. Die Quelle entscheidet, welche Bereiche sie sicher auslassen darf. Ohne Nachweis liefert sie die ganze Disk. Mit `store_id` nutzt srv standardmäßig Btrfs- und Thin-Deltas, ohne ID vollständige desync-Indizes. Zeitplan und Retention bleiben explizit. [Betrieb und Rückweg](../tasks/offsite-backups.md#choose-how-to-back-up-btrfs-images).

| Quelle | Aufnahme | Ermittlung der zu lesenden Bereiche | Neue Sicherung |
| --- | --- | --- | --- |
| Btrfs-Root und Daten-Images | Reflink, für Deltas als unveränderlicher Stand | Erst vollständig, danach lokales `btrfs send --proto 2 --no-data -p` | desync |
| LVM Thin | Bestehender Runner-Snapshot | `thin_delta` mit bestätigter Referenz, sonst vollständig | desync |
| LVM Thick | Bestehende Aufnahme im Runner | Vollständig | desync |
| RAW | Nur gemäß bestehender Volume-Regel | Vollständig | desync |
| Datenbank-Dump | Ausgabe des konfigurierten Hooks | Ganzer Stream, Länge vorher unbekannt | Bestehende Parts bis 16 MiB |

Lokale Backups bleiben unverändert. Cold Storage und Migration senden Btrfs-Protokoll 2 mit Daten. Der begrenzte Empfänger versteht auch v1. Keine neue Dirty-Block-Schicht für Thick oder RAW, keine zweite Zeitplanung und kein neuer Dienst. Die Orbs bleiben ausgeschlossen.

#### 5.9.1. Zuerst den gemeinsamen Schreibpfad herstellen

1. **Bestehendes Verhalten festhalten.** Mit demselben Diskinhalt als Image und LV prüfen, welche Chunk-IDs, Indizes und wiederhergestellten Bytes entstehen. Alte Testgenerationen für Parts, klassische `.caibx`-Indizes und v2-Prüfindizes vor dem Umbau festhalten. Ein gemischtes Manifest mit Dump muss lesbar bleiben.
2. **Nur einmal in Chunks zerlegen.** Die doppelte Arbeit in [upload](../../internal/offsite/chunks.go) und [DeltaWriter](../../internal/offsite/delta.go) zusammenführen. `Begin` wählt Voll- oder Bereichsaufnahme, `Write` verarbeitet die Daten und `finish` prüft die Abdeckung und schreibt den Index. Ein Vollscan liefert lückenlos `[0, Größe)`. Fehlende Bereiche sind nur mit geprüftem Parent zulässig. Bestehende Upload-Bündelung, Kompression, Verschlüsselung, Abbruch und Transferlimits beibehalten. Pro Aufnahme höchstens einen Disk-Index gleichzeitig bearbeiten.
3. **Format vom Lesemodus trennen.** Klassische Vollaufnahmen behalten den SHA-256 über alle Bytes und den desync-Index. Im aktivierten v2-Pfad auch bei einem Vollrückfall den 4-MiB-Prüfindex aus denselben 1-MiB-Chunks bilden. Keinen zweiten Lesedurchlauf einführen. Nur die Erzeugung des Prüfnachweises unterscheidet sich. Vorher die Grenzen für Indexgröße, Manifest und RAM prüfen. Bisher sicherbare Images außerhalb der Indexgrenze weiter als Parts sichern und den Grund ausweisen.
4. **Die Aufrufer vereinfachen.** In [captureOffsite](../../internal/provision/offsite.go) die Entscheidung `native` aus den regulären Disk-Aufrufen entfernen. Den Dump direkt an [saveStream](../../internal/offsite/stream.go) geben. Den bisherigen Image-Writer nur für Kompatibilität und Rückweg nutzen. In [CreateSeries](../../internal/offsite/store.go) genau einmal Größe, gelesene Bytes, Upload und Veröffentlichung verbuchen. Keine parallele Btrfs-Implementierung für Upload, Restore, Prüfung oder Bereinigung.

Den gemeinsamen Writer zunächst gegen die bisherigen Formate testen. Erst danach Btrfs-Images in einem Test-Store vollständig über desync sichern. Diese Zwischenstufe spart noch keinen Quellscan. Sie trennt Fehler im Formatwechsel von Fehlern bei der Bereichsermittlung.

#### 5.9.2. Btrfs-Deltas mit einer eigenen, kleinen Referenz

Der [lokale Decoder](../../internal/coldstore/delta.go) erwartet zwei schreibgeschützte Subvolumes namens `disk` mit genau einer `rootfs.img`. Heute legt Offsite temporäre Reflink-Dateien an und entfernt sie nach der Aufnahme. Zwei solche Dateien reichen für `btrfs send -p` nicht aus.

- **Machbarkeit zuerst:** Je Disk einen privaten, gleich aufgebauten Stand auf demselben Btrfs-Dateisystem testen. Aus dem bestätigten Parent einen beschreibbaren Snapshot vorbereiten und das neue Image per Reflink in die bestehende Datei übernehmen. Inode erhalten, nicht per Rename ersetzen. Danach den Stand schreibschützen und prüfen. Nur die ausgewählte Disk aufnehmen, kein ganzes VM-Verzeichnis, kein zusätzliches Pack. Prüfen, ob der Kernel bei diesem Vorgehen tatsächlich kleine Deltas erzeugt. Ein vollständiger Reflink kann große Teile der Extent-Metadaten ändern.
- **Konsistenz:** Die Vorbereitungen vor dem Freeze erledigen. Im bestehenden Aufnahmefenster alle Image-Dateien und LV-Stände fixieren. Den Gast auch im Fehlerfall wie bisher auftauen. Erst danach vergleichen, hashen und hochladen. Ohne Freeze bleibt die bisherige Konsistenzgarantie bestehen. Kein zusätzlicher Firecracker-Stopp. Ein unbestätigtes Thaw bleibt ein Fehler.
- **Wiederverwendung:** [LocalDelta](../../internal/coldstore/delta.go) prüft den lokalen Metadatenstrom. Nur identische Parent-Klone am selben Offset und ganze, beidseitig leere Prüfblöcke darf der Vergleich überspringen. Die übrigen Bereiche liest der Runner auf 4 MiB gerundet aus dem fixierten Kind. Insbesondere bleibt ein im Parent belegtes Loch im Kind eine Änderung. Es entsteht keine Streamdatei. Der private Prüfbeleg bindet Dateisystem, Subvolume, Größe, Inode, Generation und Sequence.
- **Referenz:** Den vorhandenen Schlüssel aus Store-ID und Sicherungsreihe sowie Disk-ID verwenden. Zusätzlich lokale Instanz, Dateisystem, Subvolume-UUID, unveränderlichen Zustand, Geometrie und veröffentlichte Generation prüfen. Keine Referenz von Migration oder lokalem Backup übernehmen. Pro Disk und Ziel höchstens einen bestätigten Stand plus laufenden Kandidaten halten. Vor der Aufnahme Platz und durch CoW gebundene Altblöcke berücksichtigen.

Wenn der Vergleich bei kleinen Änderungen regelmäßig die ganze Disk verarbeitet, bleibt Btrfs beim gemeinsamen Vollscan. Die vereinheitlichte Speicherung ist davon unabhängig. Keinen zweiten, weniger strengen Decoder als Ausweichlösung bauen.

#### 5.9.3. Veröffentlichung, Fehler und Rückweg

Die Bestätigung aus [Phase 5.8](../../internal/vmrunner/block_snapshot_backup.go) auch für reine Image-VMs ausführen. Heute hängt sie an einer nicht leeren Gruppe von Blockgeräten. Für gemischte VMs gibt es weiterhin genau ein Manifest, einen Termin und eine Entscheidung über die Veröffentlichung.

| Ereignis | Verhalten |
| --- | --- |
| Erste Aufnahme, Hostwechsel, alte Parts, Größenwechsel, fehlende Referenz oder 168 Stunden seit vollständiger Prüfung | Betroffene Disk vollständig lesen. Andere Disks dürfen ihre gültige Referenz nutzen. Das Prüfalter unveränderter Bereiche nie durch einen Delta-Lauf zurücksetzen. |
| Unbekannter Streambefehl, übergroße Bereichsliste oder unbrauchbarer Parent vor `Begin` | Vergleich verwerfen, vollständige Aufnahme aus dem sicheren Kind mit sichtbarem Grund. Bei unklarer Quellidentität, Abbruch oder Lesefehler abbrechen. |
| Widerspruch nach Beginn der Bereichsaufnahme | Generation verwerfen. Keine Lücken mit Nullen auffüllen und nicht mitten im Index auf einen anderen Modus wechseln. |
| Veröffentlichung | Alle referenzierten Objekte prüfen, Manifest zuletzt veröffentlichen und zurücklesen. Erst danach Kandidaten bestätigen und alte lokale Referenzen freigeben. Bei fehlender Bestätigung bleibt das veröffentlichte Backup unabhängig lesbar. |
| Absturz oder verlorene Antwort | Unter Store-Sperre Termin und Generation abgleichen. Nur eindeutig passende Kandidaten bestätigen. Sonst neu vollständig lesen. Aufräumen zweimal ausführbar machen und aktive Referenzen schützen. Auch VM-Löschung, Policy-Wechsel und entfernte Stores berücksichtigen. |

**Einführung:** Zuerst kompatible Leser, Runner und Store-Helfer installieren. Alte Parts nicht umschreiben. Für die erste desync-Generation Platz neben den alten Parts einplanen, da beide Objektarten keinen Speicher teilen. Das Indexlimit bleibt 256 MiB je Disk. Über rund 5,33 TiB fällt srv auf den klassischen Vollindex zurück, über rund 6,4 TiB auf Parts. Der optionale Anwendungsexport nutzt ebenfalls Parts.

**Rückweg:** Laufende Jobs beenden lassen und `image_mode: full` setzen. `incremental: false` schaltet Thin unabhängig davon auf Vollscans um. Den alten Parts-Modus für reguläre Images gibt es nicht mehr. Kompatible Leser und GC behalten. Alte Generationen nur durch reguläre Retention entfernen. Ein Restore benötigt weder den lokalen Parent noch ein älteres Manifest.

#### Messwerte des Machbarkeitstests

QEMU/KVM, Linux 6.12.122, btrfs-progs 6.14, 100 GiB Sparse-Image. Fünf Folgeläufe je Fall und Ziel aus derselben Startgeneration. Zeiten in ms inklusive lokalem Vergleich, Median (Minimum bis Maximum). SSH über Loopback und S3 über VersityGW im Gast messen keine WAN-Latenz.

| Fall | Lokaler v2-Stream | Image gelesen | Verzeichnis | SSH | S3 |
| --- | ---: | ---: | ---: | ---: | ---: |
| Unverändert | 197 B | 0 | 606 (339–702) | 459 (434–713) | 300 (226–376) |
| Verstreute Writes | 707 B | 12 MiB | 430 (366–607) | 528 (423–553) | 371 (326–405) |
| Zwei Discards | 521 B | 8 MiB | 390 (333–445) | 426 (297–470) | 266 (258–408) |
| 32 MiB geändert | 245 B | 32 MiB | 801 (663–842) | 760 (712–805) | 607 (490–622) |
| Reflink | 515 B | 4 MiB | 390 (295–594) | 400 (277–468) | 324 (273–346) |
| Verkleinern und wieder vergrößern | 253 B | 8 MiB | 395 (317–436) | 418 (370–483) | 310 (281–390) |

Beim Discard erzeugte v1 dagegen 53.699.299.433 Streambytes. Für Discard und Truncate stimmten die vollständigen SHA-256-Vergleiche von Quelle, Btrfs-Empfang und Offsite-Restore überein. Bei verstreuten Writes lud der klassische Vollindex wie das Delta rund 3 MiB hoch, Parts rund 32 MiB. Lokal dauerte ein einzelner 100-GiB-Vollscan dafür 505 s mit desync und 276 s mit Parts. Diese Einzelmessungen unter konkurrierender Last sind keine stabilen Durchsatzwerte. Die vollständige Paarmessung aller drei Formate nutzte 128-MiB-Images, keine dicht belegten 100 GiB. Physische I/O, CPU, RAM und Freeze-Zeiten sind in dieser Tabelle nicht erfasst.

#### 5.9.4. Abnahme und Codebilanz vor DRBD

| Prüfung | Nachweis |
| --- | --- |
| Gemeinsamer Writer | Gleiche Diskbytes aus Btrfs, Thin, Thick und RAW ergeben im gleichen Store dieselben Chunk-IDs. Zweite identische Disk lädt keine neuen Nutzdaten hoch. Geometrie, verkürztes Ende, Lücken, doppelte Bereiche und fehlerhafte Indizes prüfen. |
| Btrfs-Vergleich | Mindestens 100 Folgestände mit unveränderten Daten, verstreuten 4-KiB-Writes, Clone, Hole-Punch, Nullschreiben, Truncate und Wachstum. Jeden rekonstruierten Stand gegen einen unabhängigen Vollscan vergleichen. Fehler dürfen nie einen unvollständigen Index veröffentlichen. |
| Recovery und GC | Hegel und Mutation Audit um Abbruch vor und nach Veröffentlichung, teilweise bestätigte gemischte Disks, falsche UUID, entfernte Policy und gemeinsam genutzte Chunks erweitern. Alte Parts, neue Indizes und Dumps zusammen wiederherstellen. Nach Entfernen aller zulässigen Vorgänger erneut prüfen. |
| Firecracker | `backup`, `lifecycle` und `cluster` mit Verzeichnis, SSH und S3. Reine Image-VM und gemischte VM, Freeze-Fehler, A nach B, erster Vollscan auf B, Folgedelta, isolierter Boot auf leerem Recovery-Host. Beide Rückwegstufen prüfen. Vollständige Go-Suite und Race Detector ausführen. |
| Kosten | Für dasselbe 100-GiB-Image bisherige Parts, desync-Vollscan und Btrfs-Delta vergleichen. Sparse und schlecht komprimierbare Daten, unverändert, kleine Änderungen, Discards und hohe Änderungsrate. Je Ziel mindestens fünf Messpaare. Median und Spannweite für Laufzeit, Freeze, CPU, RAM, physische I/O, lokale Send-Bytes, gelesene Image-Bytes, Upload, Objektanfragen und temporären Platz ausweisen. Restore-Test und GC separat messen. |

**Kriterium für die Vereinfachung:** Vorher und nachher Produktionscode, Tests und Kompatibilitätscode getrennt zählen. Nach dem Writer-Umbau muss die gemeinsame Chunk-Erzeugung kleiner sein als die bisherigen zwei Wege zusammen. Den alten `native`-Schalter und doppelte Schleifen entfernen. Keine neuen backendabhängigen Verzweigungen in Restore, Retention oder GC. Den Aufwand für Btrfs-Referenzen separat ausweisen. Bleibt der Nutzen gegenüber dem Vollscan aus oder steigen die SSH-/S3-Kosten unverhältnismäßig, die betreffende Optimierung nicht zum Standard machen.

### Phase 5.9.1. Ressourcenbedarf und gemeinsame Bestätigung

Der Provisioner entscheidet einmal pro Manifest, ob die Generation veröffentlicht wurde. Btrfs und Thin erhalten dieselbe Entscheidung, auch wenn eine Bestätigung fehlschlägt. Der Runner prüft die Antwort jeder Operation auf die erwartete ID. Nach einer verlorenen Thin-Antwort darf er nur den noch offenen Kandidaten freigeben. Bei Btrfs räumt ein wiederholter Aufruf verwaiste Verzeichnisse auf, ohne den unveränderten Zustand neu zu schreiben.

Die lokale Speicherung bleibt getrennt: Btrfs tauscht eine Gruppe schreibgeschützter Images aus. Thin prüft die LV-Identitäten und den Pool, schreibt die Claims zusammen und entfernt danach die alten LVs. Ein gemeinsamer Snapshot-Treiber würde diese Unterschiede verdecken. Eine weitere Blockquelle kann den vorhandenen Bereichsstrom und Writer nutzen, sobald sie den unveränderlichen Ausgangsstand belegen kann.

#### S3: Wiederholungen sparen Anfragen, unterschiedliche Chunks bleiben teuer

Der Store merkt sich während einer Präsenzprüfung höchstens 4.096 verschiedene Chunk-IDs. Nach dem Leeren des Fensters prüft er eine wiederkehrende ID erneut. Kein Eintrag gilt für die nächste Veröffentlichung. Die Prüfung liest den Index und fragt nach der Existenz der Objekte. Die inhaltliche Kontrolle bleibt Aufgabe von `verify` und `restore-test`.

| Logische Größe und Muster | HEAD vorher → nachher, inkl. Index | Median vorher → nachher |
| --- | ---: | ---: |
| 100 GiB, alle verschieden | 102.401 → 102.401 | 7,28 s → 7,68 s |
| 100 GiB, 512 IDs im Wechsel | 102.401 → 513 | 8,40 s → 0,080 s |
| 2 GiB, alle verschieden, 20 ms je Anfrage | 2.049 → 2.049 | 5,52 s → 5,50 s |
| 2 GiB, 512 IDs im Wechsel, 20 ms je Anfrage | 2.049 → 513 | 5,48 s → 1,40 s |

Je drei Läufe auf Linux/amd64 mit zwei Go-Prozessoren, produktivem S3-Client und lokalem HTTP-Testserver. Synthetische Indexeinträge ersetzen die Nutzdaten. Die Verzögerung simuliert Latenz. Bei unterschiedlichen IDs zeigt der Test keinen verlässlichen Geschwindigkeitsgewinn. Für eine dicht belegte TiB-Disk mit unterschiedlichen Chunks muss man weiterhin mit über einer Million HEAD-Anfragen rechnen.

#### RAM: 256 MiB Index sind keine Obergrenze für den Prozess

Der Writer schreibt das caibx-Format direkt in den Objektpuffer. Ein Test vergleicht die Bytes mit `desync.Index.WriteTo`, jeweils mit und ohne Prüfsummenanhang. Der Leser reserviert bei großen Objekten mit passender Größenangabe den Platz vorab und prüft weiterhin das tatsächliche Ende.

| Logische Größe | Spitzen-RSS beim Schreiben vorher → nachher | Spitzen-RSS bei unverändertem Folgelauf vorher → nachher |
| --- | ---: | ---: |
| 1 TiB | 306 → 120 MiB | 416 → 307 MiB |
| 5.592.403 Chunks, 256 MiB Index | 1.353 → 571 MiB | 1.409 → 1.410 MiB |

Je ein eigener Prozess mit `GOMEMLIMIT=1400MiB`, Ausgangsmessung und Median aus drei neuen Läufen. Der Folgelauf umfasst die Vorprüfung, erneutes Einlesen und Schreiben des unveränderten Index. Er endet mit `capture.finish`, bevor der Store die Präsenz der Chunks prüft und das Manifest veröffentlicht. Die Erstellung des Ausgangsindex zählt zum Prozessmaximum. Die kumulierten Allokationen pro Folgelauf an der Grenze sanken von 6,65 auf 4,82 GB. Das Spitzen-RSS blieb dort praktisch gleich. Diese Messung enthält weder Nutzdaten noch parallele Sicherungen und liefert keine garantierte RAM-Grenze.

#### Btrfs: Zeitversetzte Stores halten unterschiedliche Stände fest

Im isolierten QEMU-Gast hat srv zwölf Generationen einer gestoppten 32-MiB-Disk gesichert und jede per Restore und SHA-256 verglichen. Vor jeder Aufnahme wurde die Disk vollständig überschrieben. Die ersten sechs Sicherungen gingen an A, danach abwechselnd an B und A. Beide Stores lagen außerhalb des gemessenen Btrfs.

| Belegte Btrfs-Daten inklusive aktueller Disk, abzüglich Ausgangswert | Nach Überschreiben | Nach Bestätigung und Bereinigung |
| --- | ---: | ---: |
| Ein Store im eingeschwungenen Zustand | 64 MiB | 32 MiB |
| Zwei zeitversetzte Stores | 96 MiB | 64 MiB |

Nach der VM-Löschung blieben null Referenzen und 8 KiB zusätzliche Daten. Gemessen wurde `allocation/data/bytes_used` nach Synchronisation und Subvolume-Bereinigung. Metadaten und kurzzeitige Spitzen während der Aufnahme fehlen. Für die Platzplanung zählt, wie viele unterschiedliche alte Extents die Stores gleichzeitig festhalten. Bei vollständigem Überschreiben kann jeder zeitversetzte Store eine weitere belegte Diskgröße kosten. [Messungen wiederholen](../reference/testing.md#offsite-resource-benchmarks).

## 6. DRBD erst nach gesicherter lokaler und externer Wiederherstellung

Das [bestehende Runbook](../tasks/drbd-failover.md) repliziert den ganzen Datenbestand mit zwei Hosts und `quorum off`. Es gilt **nicht** für die geplante VM-HA. Der [Firecracker-Test](../../test/qemu/drbd-vm.md) prüft beide Varianten getrennt.

Vorschlag für den Pilot: pro VM eine DRBD-9-Ressource mit Single-Primary und Protocol C. Volume 0 enthält ext4 direkt auf dem replizierten Gerät, weitere Nummern bleiben den Daten-Disks stabil zugeordnet. Beide Hosts dürfen unterschiedliche VMs aktiv betreiben. Ein unabhängiger diskless Witness beteiligt sich am Quorum. Der Gast sieht ausschließlich die DRBD-Geräte, nie die darunterliegenden LVs.

### 6.1. Quorum und Schreibfreigabe im Pilot

**Entscheidung A:** Der laufende Primary darf mit einer aktuellen Kopie und verbundenem Witness weiterschreiben, solange beide Volumes Quorum haben. Der Verlust der zweiten Kopie muss einen Alarm auslösen. Bis zum vollständigen Resync können bei einem weiteren Ausfall bereits bestätigte Änderungen verloren gehen. Ein neuer Start auf dem Peer braucht zusätzlich den Nachweis, dass der alte Schreiber ausgeschaltet und jede Disk aktuell ist.

Der [QEMU-Test](../../test/qemu/drbd-quorum.sh) nutzt [DRBD 9.2.16 mit `quorum majority`](../../test/qemu/drbd-ha.conf), zwei leere Blockgeräte pro Datenhost und einen diskless Witness. Auf beiden Volumes prüft er direkte 4-KiB-Schreibzugriffe mit `fsync` und liest die Daten zum Vergleich zurück. Die Reihenfolge der Ausfälle zählt:

| Reihenfolge | Gemessen im Drei-Knoten-Test |
| --- | --- |
| Erst Witness isoliert, dann A von B getrennt | A und B schreiben zunächst synchron weiter. Nach der Trennung meldet A auf beiden Volumes `quorum:no`. Beide Schreibprozesse blockieren. Nach Wiederverbindung mit B schließen beide ab, die Daten stimmen. |
| Nach vollständiger Synchronisation B hart beendet, dann A vom Witness getrennt | A schreibt mit Witness weiter. Nach Verlust des Witness meldet A weiterhin `quorum:yes` und bestätigt weitere Schreibzugriffe auf beiden Volumes. |

**DRBD entscheidet über laufende Schreibzugriffe.** `on-no-quorum suspend-io` blockiert bei tatsächlichem Quorumverlust. Solange DRBD Quorum meldet, hält srv den laufenden Primary auch bei vollständiger Isolation nicht zusätzlich an. Der Verlust der Replikation bleibt ein Alarm. Quorum allein berechtigt den Peer niemals zur Übernahme.

### 6.2. Übernahme und Rückweg

Beim Absturztest öffnet Firecracker die beiden DRBD-Geräte direkt. Der Testtreiber protokolliert die bestätigten Transaktionen außerhalb der Hosts. Erst nachdem der QEMU-Prozess von A nachweislich durch `SIGKILL` beendet ist, erlaubt er B die Übernahme ohne `--force`. B prüft vor der Übernahme als Secondary für beide Volumes `UpToDate` und Quorum sowie die Verbindung zum Witness. Im ersten Lauf stimmte die zufällige Kennung auf der Root-Disk. SQLite auf Volume 1 bestand die Integritätsprüfung, lieferte alle 16 bestätigten Transaktionen in Reihenfolge und las eine neue Transaktion zurück.

**Fencing, Variante C:** Bei ungeplanter Übernahme schaltet der Betreiber den gesamten alten Host manuell ab oder autorisiert einmalig `fence_command`. In beiden Fällen prüft [srv-fence](../tasks/drbd-pilot-test.md#fencing-from-the-independent-client) auf dem unabhängigen Management-Rechner über `fence_probe` die Geräteidentität, den aktuellen Stromzustand und die Wiederanlaufsperre. Der Prozessnachweis gilt nur im QEMU-Test. Die Abschaltung allein belegt keinen aktuellen Datenstand. Eine geplante Übergabe nach sauberer Demotion benötigt keine Hostabschaltung.

Der Pilot nutzt die Hooks außerhalb des Daemons. Im Dreiknotentest mit DRBD 9.2.16 blieb der Witness nach Trennung des Datenlinks für beide Hosts erreichbar. B meldete für beide Disks `Outdated` trotz Quorum. Fällt A nach ungespiegelten Schreibzugriffen aus, darf B fehlende Daten nicht durch eine erzwungene Promotion überspringen.

### 6.3. Eine VM wechselt als Einheit den Host

**Vorschlag:** srv verwaltet die VM und ihre Startberechtigung. DRBD repliziert die Blöcke und entscheidet über Schreibzugriffe. Die erste produktive Version unterstützt manuell ausgelöste Wechsel zwischen zwei fest konfigurierten Datenhosts. Weder `srv-front` noch ein ständig erreichbarer Management-Client sind zum Weiterbetrieb nötig. Der Gast bootet nach einem Wechsel neu. RAM, offene Verbindungen und laufende Prozesse wandern nicht mit.

Pro VM gibt es eine Ressource mit einer unveränderlichen ID. Volume 0 ist die Root-Disk, jede weitere persistente Disk bekommt eine feste Nummer, unabhängig von der Reihenfolge in der CLI. Keine lokalen Rest-Disks, keine einzeln umschaltbaren Datenvolumes. Normale VMs und Orbs behalten ihre bisherigen Speicherpfade. HA ist eine Eigenschaft der VM, kein zusätzlicher Pooltyp neben Thin und Thick.

| Zuständigkeit | Erweiterung im bestehenden Code |
| --- | --- |
| `internal/service` | SSH-Befehle, Hilfe, JSON, `WhoIs`, Audit und direkte Peer-Verbindung wie in [migration_host.go](../../internal/service/migration_host.go). Die Quelle koordiniert die Übergabe, das Ziel die Notübernahme. |
| `internal/store` und `internal/model` | Additive SQLite-Tabellen für Ressource, Disk-Zuordnungen und Operationen. Auf B zunächst nur eine reservierte Standby-Identität. Keine zweite aktive Instanz im Scheduler, keine Kopie von `app.db`. |
| `internal/provision` | Eine Übergangsfunktion je HA-Operation. Gemeinsame Startprüfung vor [Reconcile und Hydration](../../internal/provision/provision.go), auch bei Restart, Recovery und Boot. Bestehende VM-Sperre, Startbelege und Block-Recovery verwenden. |
| `internal/vmrunner` | Privilegierte DRBD-Aufrufe und Geräteprüfung direkt vor dem Öffnen. An [Blockoperationen](../../internal/vmrunner/block.go) und Runner-Belege anbinden. Nur registrierte Ressourcen und Volume-IDs akzeptieren, keine frei wählbaren Pfade oder Shell-Kommandos. |
| Unabhängiger Management-Client | [srv-fence](../../cmd/srv-fence/main.go) prüft die Abschaltung. Nur hier liegen Zugangsdaten für BMC oder Hypervisor. Der Witness erhält weder diese Zugangsdaten noch Gastdaten. |

**Entscheidung B:** srv legt die DRBD-Ressourcen auf allen drei Knoten selbst an, verwaltet sie und baut sie kontrolliert zurück. Der Betreiber richtet einmalig DRBD 9, die Dienste, das geschützte Replikationsnetz und die Vertrauensbeziehungen ein. Eine feste Zuordnung pro Hostpaar benennt Witness, Knoten-IDs, Adressen, erlaubte Port- und Minor-Bereiche sowie je Datenhost einen Thin- oder Thick-Pool. Pro VM sind keine manuellen Schritte auf dem Witness nötig. Fremde Ressourcen bleiben unangetastet. Die automatische Einrichtung ändert nichts an der manuellen Freigabe eines Hostwechsels.

Für die kleine Witness-VM ist eine eingeschränkte srv-Rolle vorgesehen. Sie nutzt den bestehenden SSH-Transport und eine lokale privilegierte Schnittstelle nur für den diskless Teil eigener Ressourcen. Erlaubt sind Status, Reservierung, Anwenden und Rückbau für das konfigurierte Hostpaar. Der Witness erzeugt die Konfiguration lokal aus geprüften Feldern. Er akzeptiert weder fertige Konfigurationsdateien noch Shell-Befehle oder Gerätepfade. Er braucht kein KVM, LVM, Gastnetz oder VM-Inventar. Die Rolle darf keine Primary-Rolle anfordern. Ihr Verwaltungsdienst muss für die Einrichtung erreichbar sein, entscheidet aber nie über laufende Schreibzugriffe.

### 6.4. Die SSH-API ist zugleich die CLI

Seit 6.3a stehen [ha plan und ha status](../reference/ssh-commands.md#drbd-inventory-and-planning) direkt auf den Datenhosts bereit. `ha status` liest das Inventar aller drei Knoten. `ha status pg` zeigt ohne lokale Bindung `unbound`. Port- und Minor-Zahlen berücksichtigen aktive Belegungen. Vor der Reservierung muss srv zusätzlich inaktive Konfigurationen prüfen.

6.3b verbindet `ha enable`, `ha operation`, `ha disable` und `ha purge` mit dem [Auftragsjournal](../../internal/store/ha.go) und den [Runner-Belegen](../../internal/vmrunner/ha_apply.go). 6.3c ergänzt [Wechsel und Boot-Recovery](../reference/ssh-commands.md#switch-owners-or-recover-after-a-reboot). `switch` erhöht die Generation um eins. `recover` bestätigt den letzten Besitzer nach einem Neustart ohne Generationswechsel. Bei unklarem Ergebnis bleiben die Sperren bestehen. 6.3d.2 prüft die Abschaltung, 6.3d.3 ermöglicht die [Notübernahme](../reference/ssh-commands.md#promote-a-fenced-standby). Mit `ha rejoin` kehrt der alte Host seit 6.3d.4 [als Standby zurück](../reference/ssh-commands.md#return-the-old-host-as-a-standby).

```text
ssh srv-a ha plan pg --to b
ssh srv-a ha enable pg --to b --request-id ID
ssh srv-a -- --json ha status pg
ssh srv-a ha switch pg --to b --generation 7 --request-id ID
ssh srv-b ha recover pg --generation 8 --request-id ID
ssh srv-b ha operation ID
ssh srv-b ha disable pg --pool local --generation 8 --request-id ID
```

- `plan` prüft alle drei Knoten ohne Reservierung. Es meldet Witness, Pools, Platzbedarf einschließlich Metadaten, freie Ports und Minors, fehlende Fähigkeiten, Konflikte, nötige Ausfallzeit als Schätzung oder `unknown` und blockierende Operationen. `enable` prüft unter Sperre erneut. Die erste Version verlangt eine gestoppte VM. srv erzeugt ausschließlich neue Zielressourcen.
- `status` zeigt lokal beobachtete Rolle, Besitzer, Generation, laufende Operation, Zeitpunkt und Alter der Beobachtung, Witness, Quorum, Disk- und Peer-Zustand je Volume, Resync und konkrete Sperrgründe. Fehlende Beobachtungen sind `unknown`. `inspect` und `list` markieren Standbys ausdrücklich. Sie gelten nie als zweites aktives Ziel für Routing oder Backups.
- Eigentümer dürfen den Zustand ihrer VM lesen. Nur Admins dürfen planen, binden, umschalten, zurückführen oder lösen. Hostinventar, andere betroffene VMs und Fencing-Details bleiben Admins vorbehalten. Die normale Bedienung mit `start`, `stop` und `restart` bleibt auf dem berechtigten Host erhalten. `start` führt nie eine Übernahme aus.
- Jede Änderung erhält eine eigene Request-ID. Wiederholung mit demselben Akteur und denselben Argumenten liefert den gespeicherten Stand. Andere Argumente oder eine veraltete Generation scheitern vor Nebenwirkungen. Bei `enable` bindet der Auftrag zusätzlich die VM-Inkarnation. Nach Verbindungsabbruch fragt der Client `ha operation ID` beim annehmenden Host ab. Keine blinde Wiederholung von Start, Promotion oder Abschaltung.
- JSON enthält `operation_id`, `resource_id`, `generation`, `phase`, `owner`, `blockers` und bei Status `volumes`. Annahme ist kein Abschluss. `phase` unterscheidet `pending`, `running`, `awaiting_proof`, `completed`, `failed` und `recovery_required`. Fehler wie `stale_generation`, `peer_unreachable`, `history_gap`, `fence_required` und `disk_not_current` bleiben maschinenlesbar. Abgewiesene Befehle liefern einen Exitcode ungleich null. Text, `--json` und `help` teilen einen Katalog.

Interne Peer-Befehle sind keine Admin-Abkürzung. Beide Hosts prüfen die konfigurierte Tailscale-Knoten-ID, den gepinnten SSH-Hostschlüssel der Gegenseite beim Verbindungsaufbau und die Bindung an Operation, Ressource, Richtung und Generation. Ein Migrationsticket berechtigt nie zu HA-Aktionen. `srv-front` kann später Befehle weiterreichen, darf aber bei widersprüchlichen Besitzern kein Ziel erraten.

### 6.5. Vor dem ersten Start müssen Daten und Konfiguration zusammenpassen

Der Quellhost koordiniert `enable`. Er speichert die erzeugte Ressourcen-ID vor dem ersten Peer-Aufruf. Jeder Knoten protokolliert seine lokalen Schritte unter derselben Auftrags-ID. Die Schritte `reserved`, `allocated`, `configured`, `initialized`, `synced` und `verified` konkretisieren `staging` aus Abschnitt 6.6. Der Witness überspringt die LV- und Metadatenschritte.

1. In stabiler Knotenreihenfolge reserviert srv die Ressource, je Knoten einen Port und pro Volume eine lokale Minor-Nummer. Die Datenhosts reservieren zusätzlich VM-Namen, Disk-Satz und Kapazität. Lokale Eindeutigkeitsregeln und der Abgleich mit tatsächlichen Geräten, Konfigurationen und Ports schützen auch bei gleichzeitigen Aufträgen von A und B. Bei Konflikt nur eigene bestätigte Reservierungen lösen. Nach Timeout zuerst den Auftrag abfragen. Zeitablauf allein gibt keine Nummer zur Wiederverwendung frei.
2. Beide Runner erzeugen neue LVs mit Auftrags- und Volume-Kennung und speichern deren UUIDs. Kein `create-md` auf vorhandenen VM-Disks. Jeder Knoten schreibt seine eigene Konfiguration atomar und dauerhaft, prüft sie und aktiviert nur die neue Ressource. Auf den Datenhosts vor dem Aktivieren interne Metadaten anlegen. Nach der Aktivierung sichtbare Nutzgröße, Geräteidentität, Knoten und effektive Optionen aus Abschnitt 6.1 prüfen. Auf dem Witness muss jedes Volume diskless sein. Bei Abweichung stoppen.

   Die [Erstinitialisierung im Pilot](../../test/qemu/drbd-quorum.sh) verwendet `primary --force`. Diesen Sonderfall ausschließlich im einmaligen Bootstrap einer nachweislich neuen, unbeschriebenen Ressource zulassen. Beide Runner müssen die frisch erzeugten LV-UUIDs und den initialen Metadatenzustand bestätigen. Alle drei Knoten müssen dieselbe Topologie bestätigen. Nur A darf initialisieren. Vor dem Aufruf die Berechtigung dauerhaft verbrauchen. Bei verlorener Antwort Zustand ermitteln, niemals erneut erzwingen. Für Start, Wechsel, Wiederanlauf und Rejoin existiert keine Force-Option. Ohne eindeutigen Erstzustand bleibt der Auftrag in `recovery_required`.
3. Nach bestätigtem Stillstand kopiert A die logischen Inhalte von Btrfs, Thin oder Thick über die geöffneten DRBD-Geräte. Die Originale bleiben unverändert. Sparse-Bereiche müssen auf dem Ziel nachweislich null sein. Transferlimits und [Blockvergleich](../../internal/diskhash) wiederverwenden. Größen, vollständige Prüfsummen und Synchronität aller Volumes prüfen. Ausreichend Platz für Original, beide Replikate, Metadaten und Reserve einplanen.
4. A überträgt eine versionierte Beschreibung mit VM-ID, Besitzer, Boot-Artefakt-Hashes, CPU/RAM, Disk-IDs und Reihenfolge, Netzwerkidentität, Integrationsreferenzen, Backup-Reihe und Policy. B prüft lokale Artefakte, Secrets, Netzwerk und verfügbare Kapazität. Host-PIDs, TAPs, lokale Pfade, Zugriffsschlüssel und laufende Jobs bleiben lokal. Gastidentität erhalten, hostgebundene Netzressourcen neu anlegen. Nicht übertragbare Bindungen vor dem Stopp melden.
5. Beide Seiten speichern denselben Konfigurations-Hash und die Generation dauerhaft. Änderungen, die den nächsten Boot betreffen, brauchen eine neue beidseitig bestätigte Generation. Eine offene Änderung blockiert den Wechsel. Vor dem ersten möglichen Gastschreibzugriff die alte Startzuordnung dauerhaft sperren. Davor ist ein geprüfter Abbruch zum Original möglich. Danach führt `disable` ausschließlich über eine neue, geprüfte Kopie vom aktuellen Primary zurück. Alte Images nie einfach wieder starten.

**Rückbau:** Bei abgebrochener Einrichtung und nach `disable` prüft srv auf allen drei Knoten die Bindung und offene Nutzer. Erst nach bestätigter Demotion und gesichertem Rückweg deaktiviert es die eigene Ressource, entfernt die zugehörigen Konfigurationen und gibt Reservierungen frei. Bei Teilfehlern bleiben die betroffenen IDs gesperrt. Die Daten-LVs bleiben nach `disable` mit ihren UUIDs im Inventar. Ein separater Admin-Auftrag `ha purge RESOURCE_ID --generation N --request-id ID` entfernt ausschließlich nachweislich ausgemusterte, ungenutzte Replikate nach erneuter Prüfung des Rückwegs. Kein Löschen anhand eines Namenspräfixes oder durch einen Timeout.

Hat der Standby die VM schon einmal betrieben, bleiben seine lokalen Disks, der Name und die Startsperre auch nach `purge` erhalten. Ein altes SQLite-Backup darf die veralteten Disks nicht wieder startbar machen. Erst nach bestätigtem `purge` kann dieselbe VM mit passenden lokalen Disk-Belegen die Sperre für eine neue HA-Ressource übernehmen. Der Standby startet weiterhin ausschließlich über DRBD nach einem bestätigten Besitzerwechsel.

### 6.6. Nur ein Host erhält die Startberechtigung

Der Besitzer bezeichnet den Host, der die VM starten darf. Er ist unabhängig davon, ob die VM läuft. Die lokale Operation speichert vor jeder Außenwirkung den nächsten Schritt und danach den Beleg. Der Store prüft erwartete Generation und Phase in derselben Transaktion. Eine höhere Zahl allein beweist keinen Besitz. Bei unklarer Antwort zuerst beide Journale, Runner-Belege, offene Geräte, Prozesse und DRBD vergleichen. Ein Neustart des Daemons darf eine laufende VM wiedererkennen, aber keine neue Promotion auslösen.

| Übergang | Voraussetzung und dauerhafter Abschluss | Abbruch oder unklare Antwort |
| --- | --- | --- |
| `unbound` zu `staging` zu `owned(A,7)` | Kopie und Konfiguration geprüft, B bestätigt `standby`, A bindet alle Disks gemeinsam. | Ohne geklärte Zuordnung bleiben beide Starts gesperrt. |
| `owned(A,7)` zu `releasing` | B reserviert Kapazität. A sperrt neue Starts und Jobs, merkt sich den Laufzustand, stoppt Firecracker und prüft alle Geräte auf offene Nutzer. | Vor Freigabe nur bei nachweislich unverändertem Besitz abbrechen. Ein Timeout beweist keinen Stopp. |
| `releasing` zu `released(A,7,B,8)` | Alle Volumes synchron, A demotet sauber, prüft Secondary und persistiert den unwiderruflichen Freigabebeleg für genau B. | Nach Freigabe kein lokaler Rückstart, auch wenn die Antwort verloren geht. B kann den Beleg erneut abrufen. |
| `released` zu `owned(B,8)` | B verbraucht den Beleg einmalig, prüft Konfiguration und alle Geräte erneut, promotet normal und kontrolliert die tatsächliche Rolle. Laufende VM einmal starten, gestoppte gestoppt lassen. | Bei unklarem Start `recovery_required`. Kein automatischer Wechsel zurück. Fehlgeschlagene Bereitschaft getrennt vom Besitz anzeigen. |
| `owned(B,8)` zu `rejoining(A)` | A bootet isoliert und ohne Gaststart. B bleibt Besitzer. A übernimmt die neue Generation als Standby, erst dann kontrolliert verbinden und Resync verfolgen. | Bei divergierenden Daten stoppen und beide Kopien erhalten. Kein automatisches Verwerfen einer Seite. |
| `owned(B,8)` zu `unbound` | Gestoppt auf lokale Disks zurückkopieren, vergleichen, DRBD demoten und nur B lokal freigeben. A bleibt bei vorhandenen Originaldisks in `retired`. | Keine automatische Löschung von Replikaten. Bei fehlendem Peer keine einseitige Freigabe. |

Geht die Antwort nach dem Erwerb verloren, bestätigt A mit derselben Auftrags-ID den aktuellen Besitzerbeleg von B. Bis dahin verweigert B `switch`, `recover` und `disable`, damit der Beleg auch nach einem Neustart erhalten bleibt. Bei einer eindeutigen Ablehnung vor `releasing` setzt A die Bindung in derselben Transaktion auf den unveränderten Vorgänger zurück, in der es den abgelehnten Versuch als `failed` markiert.

Nach Host-Reboot gilt für HA-VMs zunächst Startsperre, auch bei einem alten SQLite-Backup. Der Runner braucht eine vom Gastzustand unabhängige, persistente Gerätesperre. Fehlende oder widersprüchliche Zuordnungen sperren auch direkte LV-Zugriffe und alte Autostart-Pfade. Erst nach Abgleich mit dem Peer oder bestätigter Notübernahme darf ein neuer Boot die Berechtigung nutzen. Ein VM-Stopp gibt den Besitz nicht an den Peer ab.

### 6.7. Eine Notübernahme braucht zwei unabhängige Nachweise

**A ist aus** und **B hat alle bestätigten Daten** sind getrennte Aussagen. Fällt B aus, schreibt A allein weiter und fällt danach ebenfalls aus, kann B trotz abgeschaltetem A veraltet sein. In diesem Fall wartet der Betreiber auf A oder stellt ein Backup separat wieder her.

#### 6.3d.1: Kann B den letzten bestätigten Schreibzugriff nachweisen?

**Ergebnis: Nach einer Beobachtungslücke lässt sich die letzte Bestätigung aus den verbliebenen Statusdaten nicht rekonstruieren.** Die ersten fünf Fälle des [Firecracker-Tests](../../test/qemu/drbd-vm.md#can-the-standby-identify-a-missing-write) liefen je fünfmal mit einem neuen Dreiknotenverbund und DRBD 9.2.16. Alle 25 Vollvergleiche bestätigten die folgenden Ergebnisse. Der Testtreiber erfasst die zufällige Kennung, die der Gast nach `fsync` bestätigt. Er beendet A hart, prüft die Abschaltung mit `srv-fence` und vergleicht nach dem Test beide Replikate über die gesamte Nutzgröße. In dieser ersten Messreihe blieb B Secondary.

| Ablauf vor dem Ausfall von A | Beide Disks auf B | Quorum auf B | Was auf B tatsächlich fehlt |
| --- | --- | --- | --- |
| Schreibzugriff bei synchroner Replikation | `UpToDate` | ja | nichts |
| Datenlink unterbrochen, beide Hosts erreichen den Witness | `Outdated` | ja | Kennung auf der Zusatzdisk |
| Erst B isoliert, dann A vom Witness getrennt, kein weiterer Schreibzugriff | `UpToDate` | nein | nichts |
| Gleiche Isolation, A schreibt auf die Root-Disk | `UpToDate` | nein | Kennung auf der Root-Disk |
| Gleiche Isolation, A schreibt auf die Zusatzdisk | `UpToDate` | nein | Kennung auf der Zusatzdisk |

In den letzten drei Fällen stimmen die abschließenden `events2 --now`-Ausgaben je Knoten auf B und Witness nach Sortierung überein. Der letzte Schreibzugriff fand statt, als A keinen der beiden mehr erreichen konnte. Selbst ein vollständiger Mitschnitt auf B kann diesen Zugriff nicht beobachten. Nach gemeinsamem Neustart von B und Witness liefern auch der synchrone Fall und die veraltete Root-Kopie dieselben Statusdaten. Beide melden dann `UpToDate` ohne Quorum. Die Boot-IDs wechseln. Ein alter Freigabestand darf den Neustart nicht überdauern.

Das entspricht der [Tiebreaker-Regel von LINBIT](https://linbit.com/drbd-user-guide/drbd-guide-9_0-en/#s-configuring-quorum-tiebreaker): Ein diskless Witness kann helfen, Quorum zu behalten. Er kann verlorenes Quorum allein nicht wiederherstellen. Im Quellcode von DRBD 9.2.16 setzt der Tiebreaker in `drbd_state.c:calc_quorum` bereits bestehendes Quorum voraus. Die normale Promotion prüft Quorum und Datenzugriff erneut. Kein Versuch zeigte eine veraltete Kopie mit **gleichzeitig** `UpToDate` und Quorum. Daraus folgt keine allgemeine Garantie für beliebige Ausfallfolgen.

##### Variante A: Was der Kernel bei einer Promotion prüft

Die Prüfung gilt für zwei Datenhosts, einen dauerhaft diskless Secondary, Protokoll C, `quorum majority`, `suspend-io`, einen Primary und unveränderte Mitgliedschaft. Nur srv verwaltet die Geräte. Der Witness speichert keine Gastdaten.

1. Im Normalbetrieb wartet Protokoll C auf den Schreibbeleg des Peers. [Bei Verbindungsverlust](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/drbd/drbd_req.c#L1315-L1353) kann DRBD die ausstehende Antwort aus der Rechnung nehmen. Bleibt I/O erlaubt, kann [der lokale Erfolg genügen](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/drbd/drbd_req.c#L541-L575). Bei suspendiertem I/O hält DRBD die ausstehende Bestätigung zurück. Ein erfolgreiches Gast-`fsync` beweist daher nicht, dass B die Daten hat.
2. [Nach Peer-Verlust](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/drbd/drbd_state.c#L6987-L7017) kann B über den Witness erfahren, dass der Primary noch erreichbar ist. Dann markiert DRBD die lokalen Disks als veraltet. Ein ausstehender Abgleich kann B bei `Consistent` halten. Der [Tiebreaker](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/drbd/drbd_state.c#L2056-L2122) setzt bisheriges Quorum voraus. Davon getrennt kann der Treiber [gespeichertes Quorum wiederherstellen](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/drbd/drbd_nl.c#L3480-L3510), wenn der frühere Verbund außer dem lokalen Knoten nur absichtlich disklose Mitglieder enthielt. Ein Neustart ist deshalb immer eine neue Prüfgrenze für srv.
3. Der [Rollenwechsel](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/drbd/drbd_state.c#L2180-L2349) prüft konkurrierende bekannte Primaries, Datenzugriff und Quorum pro Volume. [Datenzugriff](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/drbd/drbd_state.c#L7566-L7588) kann auch über einen aktuellen Peer bestehen. Außerdem kann `drbd_set_role` [bei `Consistent` eine erneute Prüfung mit `CS_FP_LOCAL_UP_TO_DATE` auslösen](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/drbd/drbd_nl.c#L1117-L1149). Bei [Fencing-Policy `dont-care`](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/drbd/drbd_nl.c#L817-L824) setzt dieser Pfad keine externe Abschaltung voraus. Deshalb muss srv bei der Notübernahme selbst alle lokalen Disks vor und nach der Promotion prüfen und einen unabhängigen Abschaltbeleg verlangen.

**Versionsgrenze:** Die [Änderungen bis 9.2.21](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/ChangeLog#L6-L185) betreffen unter anderem die Freigabe vor Abschluss des Abgleichs nach Primary-Verlust (9.2.19), widersprüchliche `UpToDate`-Kopien nach Wiederverbindung (9.2.20) und Schreibzugriffe unmittelbar vor Peer-Verlust (9.2.21). Einige Korrekturen betreffen andere Topologien, etwa disklose Primaries. Die [Versionsprüfung](../../internal/vmrunner/ha_inventory.go) verlangt für HA jetzt mindestens 9.2.21.

##### Wie der Kernel nach der Abschaltung von A entscheidet

Im erweiterten Test fordert B nach der Abschaltprüfung tatsächlich `drbdadm primary pilot` ohne `--force` an. Der Test macht das auch bei erkennbar veralteten Daten, um die Entscheidung des Kernels zu messen. Nur der Testtreiber kann nachträglich beide Kopien vollständig vergleichen. Die folgenden Ergebnisse gelten für DRBD 9.2.16 und 9.2.21, jeweils mit demselben [Pilotaufbau](../../test/qemu/drbd-ha.conf).

| Fälle je Version | Daten auf B | Status beider Volumes auf B | Normale Promotion |
| --- | --- | --- | --- |
| `synced`, `owner-cut` | bytegleich | `UpToDate`, Quorum | 2 erlaubt |
| `split`, `reverse`, `inflight` | bestätigter Schreibzugriff fehlt | `Outdated`, Quorum | 3 abgelehnt, keine aktuellen Daten (−2) |
| `root`, `data`, `swing`, `paused` | bestätigter Schreibzugriff fehlt | `UpToDate`, kein Quorum | 4 abgelehnt (−25) |
| `idle`, `witness-first` | bytegleich | `UpToDate`, kein Quorum | 2 abgelehnt (−25) |
| Neustart von B und Witness nach `synced` bzw. `root` | zuvor bytegleich bzw. veraltet | `UpToDate`, kein Quorum | 2 abgelehnt (−25) |

Beide Versionen lehnten alle sieben veralteten Kopien ab. Die beiden Ablehnungen trotz bytegleicher Daten zeigen den Preis: Auch mit erreichbarem Witness kann ein Ausfall eine manuelle Wiederherstellung erfordern. Ein asynchrones Ereignisjournal auf B schließt die Beobachtungslücke nicht.

**Abnahme auf DRBD 9.2.21:** `drbd`, `drbd-runner`, `drbd-vm` und `ha-cluster` bestanden mit dem neuen Modul. Die identischen Ergebnisse widerlegen die im Changelog beschriebenen Fehler älterer Versionen nicht. Bei unklarer Historie, geänderter Mitgliedschaft oder widersprüchlicher Generation bleibt die VM gesperrt. Für die spätere Promotion muss srv zusätzlich zum Abschaltbeleg die erwarteten Geräte, den Witness und für jedes lokale Volume `UpToDate` mit Quorum verlangen. Nur regulär promoten und vor dem Start auch `Primary` und `suspended:no` prüfen. Kein Rückgriff auf `--force` oder einen alten Statusbeleg.

#### 6.3d.2: Eine Abschaltung gilt für den Host, eine Übernahme für eine VM

`ssh srv-b ha takeover pg --prepare --generation 7 --request-id ID` prüft als Admin-Auftrag die lokale Standby-Bindung, verfügbare Datenbelege und die Zielvoraussetzungen aus 6.3c. B reserviert die VM und zeigt Asset, betroffene Gäste und fehlende Inventardaten an. Bei unvollständigem Inventar gilt der gesamte Host als betroffen. `--prepare` schaltet nichts ab, promotet keine Disk und verleiht kein Startrecht.

Der Betreiber schaltet A manuell ab oder autorisiert auf dem Management-Rechner einmalig `srv-fence power-off ASSET`. Vor dem Hook die Autorisierung dauerhaft verbrauchen. Pro Host nur einen offenen Abschaltversuch zulassen, auch bei parallelen VM-Aufträgen. Nach Timeout oder verlorener Antwort ausschließlich `check-off` ausführen. Eine weitere VM braucht einen eigenen Daten- und Besitznachweis, aber keine zweite Abschaltung.

Erst nach der Abschaltung fordert der zugelassene Management-Client bei B eine einmalige Challenge an. Sie bindet Auftrag, Ressource, VM-Inkarnation, beide Hosts, Asset, Boot von B, Generation 7 und 8 sowie Konfigurations-Hash. Der Client prüft den gepinnten SSH-Hostschlüssel, führt die unabhängige Probe erneut aus und übergibt die Antwort per stdin an `ssh srv-b ha takeover pg --confirm ID`. B prüft die dedizierte `WhoIs`-Identität, Asset, frischen Messzeitpunkt, Strom aus und dauerhafte Wiederanlaufsperre. Kein `--fenced`, keine Belege in argv oder Logs. Nach 30 Sekunden oder Neustart von B verfallen offene Challenges. Nur Challenge und Probe erneuern, niemals den Hook wiederholen.

Der [Auftrag](../../internal/store/ha_takeover.go) bleibt nach erfolgreicher Prüfung in `awaiting_proof`. Der Schritt `proof_checked` dokumentiert nur das Ergebnis. Er erlaubt weder eine spätere Promotion noch den VM-Start. `ssh srv-b ha takeover pg --cancel ID` stellt die vorherige Standby-Bindung wieder her. Die Abschaltsperre auf dem Management-Rechner bleibt bestehen.

#### 6.3d.3: B übernimmt den vollständigen Disk-Satz

`srv-fence takeover rack-a pg ID` fordert eine eigene Challenge für die [Notübernahme](../../internal/service/ha_promotion.go) an. `confirm` kann diese Challenge weder ausstellen noch einlösen. Die [Startvorbereitung](../../internal/provision/ha_switch.go) übernimmt die VM wie beim geplanten Wechsel. Die [Geräteprüfung](../../internal/vmrunner/ha_drbd_check.go) akzeptiert den fehlenden früheren Besitzer nur mit eigenem Übernahmebeleg. `switch`, `recover` und `disable` reservieren den Standby vor der ersten lokalen Änderung.

| Schritt auf B | Voraussetzung und Folge bei Abbruch |
| --- | --- |
| `awaiting_proof` | Konflikte mit Wechsel, Rückbau, Wartung und weiteren Übernahmen ausschließen. Ein offener Besitzerwechsel oder eine unklare Generation sperrt die Übernahme. Vor Verbrauch darf B nur seine eigenen Reservierungen lösen. Die externe Hostsperre bleibt bestehen. |
| `promoting` | Unter VM-Sperre Datenstand bis zur Abschaltung, Probe, Witness, Quorum, Secondary, `UpToDate` und Identität aller Volumes erneut prüfen. Challenge-Verbrauch und Absicht für B, Generation 8, atomar speichern. Vor normaler Promotion im Runner nochmals prüfen. Keine Force-Option. |
| `owned(B,8)` | Erst nach bestätigter Primary-Rolle des gesamten Satzes Besitzer und bootgebundenes Startrecht dauerhaft speichern. B übernimmt die Backup-Reihe. Die VM bleibt zunächst gestoppt. Ein explizites `start` benötigt den geprüften Übernahmebeleg für genau diesen Boot und Disk-Satz, solange A fehlt. |
| `recovery_required` | Bei unklarem Ausgang Journal, Runner-Belege, Geräte und Prozesse abgleichen. Keine erneute Promotion auf Verdacht. Vor noch ausstehender Promotion frische Nachweise verlangen. Nach Neustart kein automatischer Gaststart. Bei ungeklärtem Besitz bleiben beide Startpfade gesperrt. |

`ha operation ID` zeigt den letzten belegten Schritt. `ha takeover pg --reconcile ID` bestätigt eine bereits erfolgte Promotion auf demselben Boot, ohne sie zu wiederholen. Bei nachweislich unverändertem Secondary kann der Manager mit einer neuen Probe denselben Auftrag fortsetzen. `ha status pg` unterscheidet fehlende Historie, veraltete Disk, fehlende Abschaltprobe und ausstehenden Rejoin. Ein fehlgeschlagener Gaststart gibt A kein Recht zurück. Nach dem Start entscheidet weiterhin ausschließlich DRBD über laufende Schreibzugriffe.

#### 6.3d.4: A kehrt isoliert als Standby zurück

Der [Ablauf für den Betrieb](../reference/ssh-commands.md#return-the-old-host-as-a-standby) setzt ein Wartungsfenster je VM voraus. Die externen Sperren und beide `srv-fence`-Prüfungen liegen beim Betreiber. `ha rejoin --inventory` zeigt alle lokalen Bindungen. Beim Rejoin vergleichen beide Datenhosts und der Witness ihre aktiven Ressourcen mit dieser Liste. Der Runner auf A behält eine eigene Liste außerhalb von SQLite, bis alle Ressourcen auf diesem Boot als synchronisierte Standbys bestätigt sind.

Der erste Aufruf mit neuer ID reserviert die gestoppte VM. `isolated` erlaubt dem Betreiber die gezielte Portfreigabe. Der zweite Aufruf mit derselben ID prüft die Generationen erneut. Bei unterschiedlichen DRBD-UUIDs muss die Bitmap von B direkt auf A verweisen. Bei gleichen UUIDs oder wenn B keine geänderten Blöcke meldet, vergleicht srv die vollständigen Nutzdaten. Erst dann schreibt A `connecting` und verbindet die Ressource. Während des Resyncs bleibt der Gast gesperrt. Bei einer verlorenen Antwort lässt sich der Auftrag auf denselben Boots fortsetzen.

1. Vor dem Einschalten alle Ressourcen des abgeschalteten Hosts abgleichen, auch VMs mit Besitzer B und noch ungeklärte Übernahmen. Der Management-Client prüft mit `srv-fence -blocked check-off ASSET` die gesperrten Replikationswege. Nur einen isolierten Wartungsboot ohne Autostart, Gastnetz oder automatische DRBD-Verbindung zulassen. Danach `-blocked check-on` und den tatsächlichen Wartungszustand prüfen. Ohne garantierte Isolation bleibt A aus.
2. `ssh srv-b ha rejoin pg --generation 8 --request-id ID` gleicht beide Journale und die Geräteidentitäten ab. A entzieht alte Startrechte dauerhaft, auch gegenüber einer zurückgespielten SQLite-Datenbank, und bestätigt Generation 8 als Secondary. B bleibt Besitzer. Hostweite Sperren erst lockern, wenn alle betroffenen Ressourcen gesichert sind. Wo möglich nur die geprüfte Ressource verbinden.
3. Vor dem ersten möglichen Überschreiben die Richtung B nach A nachweisen. Bei unklarer Abstammung, divergierenden Daten oder falscher Richtung beide Kopien getrennt erhalten. Kein automatisches Verwerfen. Erst nach vollständigem Resync und Prüfung aller Volumes auf beiden Hosts den Normalbetrieb freigeben. Ein Rückwechsel erfordert einen neuen `ha switch`.

#### 6.3d.4a: Live-Rejoin ohne zweiten Gaststopp

**Ziel:** Nach der Notübernahme bedient dieselbe Firecracker-Instanz auf B weiter Anfragen, während A als Secondary zurückkehrt. Nur A bootet in Wartung. B bleibt Primary und behält die Besitzgeneration. Es gibt weder eine zweite Promotion noch einen automatischen Rückwechsel. „Live“ bedeutet hier: srv stoppt, pausiert und startet den Gast nicht. DRBD kann einzelne Schreibzugriffe verzögern oder bei Quorumverlust das I/O anhalten.

**Vorschlag für die erste Freigabe:** `ha rejoin … --live` nur für eine bereits laufende VM und einen eindeutig belegten Disk-Satz. Der bisherige Befehl bleibt für gestoppte Gäste unverändert. Keine automatische Umschaltung auf einen Gaststopp. Erst die Ausfalltests entscheiden, ob der Live-Pfad später Standard werden kann. Kein neuer Dienst, kein `srv-front`, keine RAM-Kopie und keine LVM-Snapshots unter einem schreibenden DRBD-Gerät.

##### Was der Treiber übernimmt und was srv nachweisen muss

| DRBD 9.2.21 | Konsequenz für srv |
| --- | --- |
| [Überlappende Anwendungs- und Resync-Zugriffe](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/drbd/drbd_receiver.c#L2947-L2983) können aufeinander warten. [Der Treiber stellt zurückgestellte Anfragen erneut zu](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/drbd/drbd_req.c#L2392-L2417). | B schreibt ausschließlich über die bereits geöffneten DRBD-Geräte. Die laufende Replikation und die Reihenfolge der Schreibzugriffe bleiben Aufgabe des Kernels. Latenz unter Last messen. |
| [Der Handshake](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/drbd/drbd_receiver.c#L6152-L6204) kann bei geänderten UUIDs erneut verbinden. [Die direkte Bitmap-Beziehung](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/drbd/drbd_receiver.c#L6323-L6346) liefert eine Richtung, aber die endgültige Strategie hängt auch vom Disk-Zustand ab. | `get-gi` ist keine atomare Connect-Freigabe. Vor dem ersten Connect müssen alle Volumes die Vorprüfung bestehen. Im Pilot die tatsächliche Kernelentscheidung einschließlich der Zeit zwischen letzter Beobachtung und Connect prüfen. Nachträgliches Polling kann kein Überschreiben verhindern. |
| [Gleiche UUIDs](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/drbd/drbd_receiver.c#L6234-L6273) beweisen keine gleichen Daten. [Der Schutz eines Primary vor der Zielrolle](https://github.com/LINBIT/drbd/blob/drbd-9.2.21/drbd/drbd_receiver.c#L7329-L7364) greift nur unter bestimmten Bedingungen. | Weder die Rolle noch Quorum allein genügen. Effektive Optionen auf allen Verbindungen prüfen: Protokoll C, Single-Primary, kein Auto-Promote, `rr-conflict disconnect`, alle `after-sb-*` auf `disconnect`, keine automatische Konfliktauflösung. Keine Force-, Invalidate- oder Discard-Befehle. Fehlt der Nachweis, bleibt A isoliert. |

##### Zulassung pro Volume, Entscheidung pro VM

Die bisherige [Abstammungsprüfung](../../internal/vmrunner/ha_lineage.go) aufteilen: Identität und Topologie, Generationen, optionaler Inhaltsvergleich. Erst Metadaten beider Seiten lesen, dann nur die erforderlichen Volumes vergleichen. Heute liest A bei leerer eigener Bitmap auch dann die komplette Disk, wenn B eine eindeutige Änderung meldet. Die Optimierung darf nie den Gleichheitsnachweis ersetzen.

1. A bleibt ohne Verbindungen, ohne Gast und ohne offene Nutzdatenzugriffe. Erlaubt sind nur die bisherigen Secondary-Zustände und eine leere Bitmap-UUID Richtung B. B muss lokal auf **jedem** Volume `UpToDate`, mit Quorum, `Primary`, nicht suspendiert und mit dem erwarteten diskless Witness verbunden sein. Beide Seiten prüfen Zuordnung, Größe, Minor, LV-UUID, Konfiguration und GI-Flags. Auch abgehängte Volumes zählen.
2. **Direktes Delta:** Die aktuellen UUIDs unterscheiden sich, Bs Bitmap-UUID für A entspricht As aktueller UUID und B meldet geänderte Blöcke. Die UUIDs ohne Rollenbit vergleichen. Auf B dürfen Schreibzähler und die Anzahl geänderter Blöcke fortschreiten. Keine ruhende Disk verlangen. Vor Connect erneut lesen und auf dieselbe Abstammung prüfen. Keine gemeinsame History als Ersatz. Keine Richtung aus einer einzelnen Zählerprobe ableiten.
3. **Gleichheit:** Gleiche aktuelle UUIDs mit leeren Bitmap-UUIDs oder direkte Abstammung ohne geänderte Blöcke erfordern weiterhin den vollständigen Inhaltsvergleich. Im Pilot nur dann live zulassen, wenn sich ein unverändertes Leseintervall auf B zuverlässig nachweisen lässt. Über das aktive DRBD-Gerät lesen, niemals über das beschriebene Backing-LV. Vorher und nachher Geräteidentität, Generation, ausstehendes I/O, Schreib- und Discard-Aktivität prüfen. Zähler allein reichen ohne Nachweis ihrer Semantik nicht. Bei nicht belegbarer Stabilität, etwa bei laufenden Discards oder fehlendem Lesezugriff, vor der Reservierung `needs_stopped_rejoin` melden. Kein unbegrenztes Wiederholen. Ohne positiven Pilotbefund bleibt dieser Fall ausschließlich im gestoppten Pfad.
4. **Konflikt:** Abweichende Hashes, Gegenrichtung, fremde Geräte oder ungeklärte Historie sperren den gesamten Satz. Auch ein späteres Dirty-Bit darf einen erkannten Datenkonflikt nicht heilen. Den Konflikt außerhalb von SQLite festhalten. Beide Kopien erhalten, Ports geschlossen lassen und manuell untersuchen. Ein Gaststopp beseitigt keinen Datenkonflikt.

##### SSH-API und persistente Schritte

Befehle auf B, nach denselben externen Abschalt-, Isolations- und Einschaltprüfungen wie in 6.3d.4:

```text
ssh srv-b ha rejoin --inventory
ssh srv-b ha rejoin pg --generation 8 --request-id ID --live
ssh srv-b ha operation ID
# Erst bei isolated die Ports dieser Ressource zu B und Witness öffnen.
ssh srv-b ha rejoin pg --generation 8 --request-id ID --live --connect
```

`--live` bindet den Modus an den Auftrag. Die erste Form darf auch bei verlorener Antwort niemals verbinden. Nur `--connect` mit derselben ID setzt einen bestätigten Live-Auftrag fort. Bei unbekannten Optionen oder älteren Peers vor dem ersten schreibenden Schritt ablehnen. `ha status` zeigt B weiterhin als Besitzer, getrennt davon Schritt, blockierendes Volume, Grund und verbleibende KiB pro Volume. Fehlende Messwerte sind unbekannt, nicht null. Nur aktuelle Runner-Belege erlauben einen Übergang.

| Schritt | Dauerhafte Wirkung und Verhalten nach Abbruch |
| --- | --- |
| Vorprüfung | Alle drei Knoten bestätigen Modus, Inventar, Vorgänger und Boot. B bestätigt den laufenden Startversuch. A darf für die Prüfung bereits isoliert als Secondary angehängt werden, aber erst nach Entzug alter Startrechte unter der Wartungssperre. Dazu die heutige Kopplung von Attach und Besitzerreservierung lösen. B behält bis zur Zulassung seinen bisherigen Beleg. Bei Abbruch vor Reservierung muss der gestoppte Weg denselben isolierten Zustand übernehmen können. |
| `reserved` | B bindet Auftrag, Vorgänger, Generation, Topologie, Disk-Satz, drei Boot-IDs und Startversuch. SQLite und Runner sperren neue Starts und konkurrierende Änderungen. Der bestehende Prozess bleibt unberührt. Bei Teilfortschritt nur denselben Auftrag vervollständigen. |
| `isolated` | Alle Richtungsnachweise liegen vor. Der Betreiber darf nur die Ports dieser Ressource öffnen. `--connect` prüft alles erneut. Ändert sich der Fall vor dem Connect, keine alte Freigabe verwenden. |
| `connecting` | A speichert die Freigabe vor dem ersten Connect. Jeder Wiederanlauf prüft alle drei Boots und die gebundene Ressource, auch zwischen Daten- und Witness-Verbindung. Nur fehlende Pfade verbinden. Kein erneutes isoliertes Attach und keine Gegenrichtung zulassen. |
| `syncing` | Aus `connecting` und dem aktuellen DRBD-Status abgeleitet, kein zweites Fortschrittsjournal. B darf Quelle, A Ziel sein. Bereits fertige Volumes dürfen `Established` melden. Die Instanzsperre nicht über den gesamten Resync halten. Nach begrenzter Wartezeit Fortschritt zurückgeben. Wiederholung oder Dienstneustart setzt denselben Auftrag fort. |
| `owned` / `standby` | Erst nach vollständiger Synchronisierung aller Volumes auf A und B, `Established`, beidseitig `UpToDate`, Quorum und bestätigtem Witness in der Reihenfolge A, Witness, B abschließen. Kein globales Warten auf leere Gast-I/O-Queues. Ein verlorener Abschluss lässt sich aus passenden Runner-Belegen nachtragen. Erst alle Standbys zusammen erlauben A den normalen Dienststart. |

##### Umsetzung in kleinen, prüfbaren Schritten

1. **6.3d.4a.1 – Machbarkeit ohne Produktänderung.** In [DRBD-QEMU](../../test/qemu/drbd_vm.py) und [HA-Cluster](../../test/qemu/ha_cluster.py) laufende Schreiblast über Root und Datenvolume erzeugen. Erkunden, ob normale Verbindung bei direkter Abstammung unter allen zugelassenen Zuständen nur B → A zulässt. Kernel-Strategie, Rollen, erste Schreibzugriffe und extern bestätigte Transaktionen erfassen. UUID-Wechsel im Handshake erzwingen. Gleichheitsfall separat prüfen. Wenn die Richtung vor dem ersten Schreibzugriff nicht gesichert ist, diesen Fall nicht freigeben.
2. **6.3d.4a.2 – Runner.** [Rejoin](../../internal/vmrunner/ha_rejoin.go), [DRBD-Prüfung](../../internal/vmrunner/ha_drbd_check.go) und [Geräteprüfung](../../internal/vmrunner/block_linux.go) um den exakt belegten laufenden Besitzer ergänzen. Statt `storageIdleLocked` nur auf B für diesen Auftrag die Startquittung, Boot-ID, Prozessidentität und offenen Geräte des konkreten Firecracker-Prozesses prüfen. Fremde Öffner, vertauschte Minors oder unklare PID ablehnen. Keine pauschale Ausnahme für offene Geräte. Vorhandene Prüfungen für A, den Witness und gestoppte VMs beibehalten.
3. **6.3d.4a.3 – Journal und Koordinator.** [Store](../../internal/store/ha_rejoin.go), [Service](../../internal/service/ha_rejoin.go), Peer-RPC und Status gemeinsam erweitern. Modus und Laufzeitbeleg im versionierten Auftragsinhalt speichern. Altaufträge bleiben gestoppt. Die laufende VM darf die Sperre überleben, der Beleg darf keinen neuen Start erlauben. `switch`, `disable`, `purge`, `recover`, zweite Übernahme, konkurrierende Backups und automatische Neustarts ablehnen. Backup-Reihe und fällige Jobs erhalten. Statusabfragen und einen expliziten Gaststopp ermöglichen. Kein neuer Scheduler.
4. **6.3d.4a.4 – Fehler und Rückweg.** Vor `connecting` mit nachgewiesen geschlossenen Pfaden und unveränderten Boots denselben Auftrag nach explizitem Gaststopp kontrolliert auf die strengere Prüfung aus 6.3d.4 umstellen. Keine alten Startrechte auf A wiederherstellen. Ab `connecting` niemals zurückrollen: bei Gastende ohne Neustart fertig synchronisieren, bei Linkverlust die vorhandene Richtung erneut prüfen. Bei Bootwechsel, unklarer Richtung oder Verlust von B keine automatische Übernahme auf A. DRBD entscheidet über laufendes I/O. Neue Starts bleiben bis zur manuellen Klärung gesperrt. Für ein Software-Downgrade zuerst alle Live-Aufträge abschließen.

##### Abnahme vor der Freigabe

- Beide Ausfallrichtungen mit zwei VMs, gemischten Volumes, unverändertem Volume und bewusst gedrosseltem Resync testen. Die externe Prüfinstanz muss erfolgreiche Gasttransaktionen **während** `SyncSource`/`SyncTarget` sehen. Vorher und nachher dieselbe Gast-Boot-ID, derselbe Startversuch und Firecracker-Prozess. Kein Pause-, Stop- oder Start-RPC durch den Rejoin. Anschließend geplant zurückwechseln und jedes bestätigte `fsync` auf beiden Disks gegen das externe Journal prüfen.
- Dieselben Blöcke während des Resyncs überschreiben, verwerfen und erneut schreiben. Ersten Schreibzugriff zwischen beiden Prüfungen, leeres Delta, falsche Bitmap, abweichende Nutzdaten und ein einziges falsches Volume prüfen. Vor Freigabe null Connect-Aufrufe bei Ablehnung. Beide Kopien im Konfliktfall unverändert erhalten.
- Antwortverlust und Prozessabbruch an jeder Journalgrenze, getrennte Daten- und Witness-Links, Neustart jedes Knotens, Gastende, veraltetes SQLite und zweite Request-ID abdecken. Zweimalige Recovery, nie zwei Startrechte. Die Tests aus 6.3d.4 unverändert als Kontrollgruppe behalten. Hegel um laufende Instanz versus neues Startrecht erweitern. Mutationen für fehlende Boot-, Öffner-, Richtungs- und Modusprüfungen ergänzen.
- Baseline ohne Rejoin, gestoppten Rejoin und Live-Rejoin unter derselben Last vergleichen. Je fünf Läufe mit kleinen und großen Deltas. Längste Antwortlücke, p99 der Gast-`fsync`-Latenz, Dauer bis zur Redundanz, lokale Lesebytes und Netzbytes ausweisen. Im direkten Deltafall darf srv keine vollständige Disk lesen. Keine Latenzgarantie vor den Messungen. Vor Freigabe zwei unabhängige Reviews zu Datenrichtung und Recovery.

##### 6.3d.4a.1: Messung am laufenden Gast

Der [Pilot](../../test/qemu/drbd_live.py) läuft außerhalb des produktiven Rejoin-Pfads. Zwei QEMU-Datenhosts mit je zwei 128-MiB-Disks und ein diskless Witness verwenden DRBD 9.2.21, Protokoll C und einen auf 4 MiB/s pro Volume gedrosselten Empfänger. Der Firecracker-Gast schreibt alle 40 ms, soweit das I/O es zulässt. Er bestätigt eine Sequenznummer und einen zufälligen Wert erst nach `fsync` auf Root und Datenvolume. Nach dem Rollenwechsel liest ein neuer Gast beide Journale und prüft sie gegen die extern erfassten Bestätigungen.

Je fünf Läufe pro Zeile, abwechselnd A und B als Quelle. Der Benchmark hängt den Standby sauber aus und isoliert wieder an. Er misst damit den Rejoin ohne die Zeit für Fencing, Notübernahme oder Wartungsboot. Zum vorgegebenen Delta je Disk kommen ext4-Metadaten und Gastschreibzugriffe hinzu. Bei der kleinen Last fällt insbesondere der erste Mount ins Gewicht.

| Delta je Disk | Gast | Connect bis redundant | Größte ACK-Lücke bzw. Stopp bis erstes ACK | p99 `fsync` | Lokal gelesen | Netzwerk TX |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| 4 MiB | live | 7,19 s | 0,46 s | 124,7 ms | 16,3 MiB | 20,5 MiB |
| 4 MiB | gestoppt | 2,29 s | 8,31 s | 28,0 ms | 9,2 MiB | 9,8 MiB |
| 40 MiB | live | 50,00 s | 1,89 s | 112,5 ms | 87,0 MiB | 124,1 MiB |
| 40 MiB | gestoppt | 11,66 s | 25,87 s | 25,3 ms | 81,2 MiB | 85,8 MiB |

Die Lückenspalte zeigt Maxima. Live misst die monotone Gastuhr den Abstand zweier ACKs. Beim Stopp misst der Treiber ab Stoppanforderung bis zum ersten beobachteten ACK nach Neustart, inklusive serieller Testausgaben und Journalprüfung. Alle anderen Spalten zeigen Mediane der fünf Messwerte. Das p99 nimmt pro Transaktion den langsameren der beiden `fsync`-Aufrufe, beim gestoppten Gast erst nach dem Neustart. In den 20 Vorläufen ohne Rejoin lag der Median der p99 bei 17,4 ms, die längste Lücke bei 0,34 s. Die Zähler der Quelle umfassen beide virtuellen Backing-Disks bzw. das gesamte ausgehende virtuelle Netz einschließlich Protokollverkehr. Der spätere Kontrollstart zählt nicht mit.

**Abwägung:** Der laufende Gast verkürzt die Unterbrechung, verlängert aber das Zeitfenster mit nur einer aktuellen Kopie. Bei 40 MiB dauerte es im Median gut viermal so lange bis zur Redundanz. Die Messwerte aus verschachtelter Virtualisierung sind keine Latenzgarantie. Der direkte Pfad prüft Metadaten ohne Vollscan. Bei leerem Delta oder ungeklärter Richtung bleibt die bisherige Sperre erforderlich.

##### 6.3d.4a.1: Was die Ausfälle belegen

Bei harter Abschaltung in beiden Richtungen entschied DRBD für beide Volumes `source-use-bitmap` auf dem neuen Besitzer und `target-use-bitmap` auf dem Rückkehrer. Die vollständigen Geräte-Hashes stimmten nach dem Rückwechsel jeweils überein. Bei zwei Durchläufen der Ausfallmatrix lasen die Gäste insgesamt 7.304 Transaktionen zurück (1.759 und 1.795 im ersten, 1.845 und 1.905 im zweiten Durchlauf). Darunter waren alle extern bestätigten Einträge. Zwischen der letzten Abfrage und der Abschaltung können weitere Transaktionen auf beiden Disks angekommen sein.

| Versuch | Beobachtung |
| --- | --- |
| Datenpfad während des Resyncs getrennt und erneut verbunden | Beide Volumes behielten ihre Richtung. Die Gast-Boot-ID und die Firecracker-PID blieben gleich. |
| Witness-Link des Rückkehrers getrennt, danach Witness neu gestartet | Der Gast lief weiter. Erst nach Rückkehr des Witness und vollständigem Resync zählte der Test den Satz als redundant. |
| Überschreiben, Discard und erneutes Schreiben | Auf beiden Disks lag die Testregion außerhalb des Dateisystems. Der Vergleich nach dem Resync schloss diese Blöcke ein. |
| Gastende während des Resyncs | DRBD synchronisierte ohne Neustart fertig. Erst nach dem geplanten Wechsel startete der Prüfgast. |
| Erneuter Ausfall eines Datenhosts | Nach Verlust des Besitzers blieb das unvollständige Ziel Secondary. Nach Verlust des Ziels schrieb der Besitzer weiter. Beide Neustartversuche hängten die alten Disks ohne Verbindung an. Der Test erteilte keine neue Startfreigabe. |
| Erste 4 KiB während des UUID-Austauschs | Der Versuchsaufbau verzögerte die UUID-Nachricht des Peers. Die Besitzer-UUID wechselte, der alte Wert wurde Bitmap-UUID. DRBD synchronisierte das geänderte Volume vom Besitzer und meldete `no-sync` für das andere. Beide Gerätepaare waren danach gleich. Das belegt keine generelle Wiederholung des Handshakes. |
| Gleichheit ohne Digest, danach nur ein geändertes Volume | `CheckHALineage` wies den Satz zuerst wegen Volume 0, dann wegen Volume 1 zurück. Der Handshake-Versuch mit anfangs identischen Testdisks ist eine getrennte Negativkontrolle. Falsche Bitmaps, vertauschte Volumes und leere direkte Deltas prüft der Go-Adapter mit synthetischen Eingaben. |

Im [srv-Cluster](../../test/qemu/ha_cluster.py) lief die Last während der isolierten Rückkehr. Die SSH-API lehnte den Rejoin vor der Reservierung ab. Nach dem regulären Stopp, Rejoin und Rückwechsel stimmten 79 bzw. 93 Einträge auf beiden Disks mit dem externen Sollwert überein. Der Cluster prüft auch manipulierte Nutzdaten bei gleicher Generation, verlorene Antworten, zurückgespielte SQLite-Stände, alte Boot-Belege und neue Request-IDs. Diese Prüfungen betreffen weiterhin den **gestoppten** Pfad.

##### 6.3d.4a.2: Der Runner prüft den laufenden Besitzer

Der [Runner](../../internal/vmrunner/ha_rejoin.go) lässt den Gast auf B nur weiterlaufen, wenn seine Startquittung zur VM, Ressource und Besitzgeneration gehört. Er gleicht den Startversuch und den Host-Boot mit der Anfrage ab und prüft über den Firecracker-Socket die PID und den Prozessstart. Die [Geräteprüfung](../../internal/vmrunner/ha_live_devices.go) vergleicht die offenen Deskriptoren mit den Laufwerken im Jail, den zugewiesenen Minors, Größen und den beim Start gespeicherten Disk-Sequenznummern. Fremde Öffner sperren den Satz. Ältere Startquittungen reichen für den Live-Pfad nicht aus.

Auf B prüft der Runner zusätzlich jedes DRBD-Gerät mit einem kurzen exklusiven Öffnungsversuch. Das erkennt auch ein auf dem Host eingehängtes Dateisystem ohne offenen Benutzerprozess. Die effektive DRBD-Konfiguration muss bei Konflikten die Verbindung trennen und `always-asbp` ausdrücklich deaktivieren.

Die erste Abfrage auf B liefert nur eine Beobachtung. B prüft die Abstammung erneut mit den Daten von A und stellt erst nach dauerhafter Reservierung eine Freigabe aus. Vor dem Verbinden gleicht A Auftrag, Besitzgeneration und Firecracker-Startversuch mit seinem Journal ab und prüft die Abstammung gegen seine lokalen Generationen. Die Freigabe setzt einen vertrauenswürdigen Koordinator voraus.

Nur ein direktes, positives Delta auf **jedem** Volume genügt, auch auf abgehängten Disks. Bei gleicher Generation oder leerem Delta meldet der Runner `needs_stopped_rejoin`. Er liest auf dem Live-Pfad keine Disk zum Inhaltsvergleich und stoppt den Gast nicht automatisch. Widersprüche sperren den Satz auch dann, wenn ein anderes Volume lediglich einen Inhaltsvergleich braucht.

Das Runner-Journal bindet den Auftrag an den Vorgänger und den laufenden Startversuch. Eine Wiederholung kann weder den Modus noch den Prozess wechseln. Der [Dreiknotentest](../../test/qemu/ha_runner.go) steuert die Runner direkt.

##### 6.3d.4a.3: Der Koordinator trennt Prüfung und Verbindungsfreigabe

Der [SSH-Befehl](../reference/ssh-commands.md#live-rejoin) verlangt direkten Adminzugriff auf B. Alle drei Runner prüfen zuerst den Vorgänger auf ihrem jeweiligen Boot. A darf anschließend im Wartungsmodus die Geräte getrennt anhängen. Sein alter Startbeleg ist auf diesem Boot ungültig. Bis B die Richtung bestätigt, behalten beide Datenbanken ihre bisherigen Bindungen. Bei `needs_stopped_rejoin` vor der Reservierung kann der Betreiber daher den gestoppten Weg wählen.

Bs Runner sperrt neue Starts, bevor das [SQLite-Journal](../../internal/store/ha_rejoin.go) `reserved` meldet. Der Beleg bindet den Auftrag an den Administrator, die drei Boot-IDs und den laufenden Startversuch. Fehlt der SQLite-Eintrag nach einem Abbruch, kann derselbe Administrator ihn mit derselben ID aus dem Runner-Beleg wiederherstellen. Ohne Live-Bindung gilt der bisherige gestoppte Ablauf.

Der [Koordinator](../../internal/service/ha_rejoin.go) prüft vor dem ersten Connect die Abstammung erneut. Nur `--live --connect` mit derselben ID darf die Verbindung freigeben. Hat A diese Freigabe bereits dauerhaft vermerkt und steht B nach einer Datenbankwiederherstellung wieder auf `reserved`, prüft `--live` die Belege aller drei Runner und trägt `connecting` ohne Verbindungsaufruf nach. Während der Synchronisierung gibt der Befehl den Zwischenstand zurück und löst die VM-Sperre. `ha status` zeigt die verbleibenden KiB und die aktuelle Datenrichtung auf beiden Hosts. Kein Messwert ersetzt die Abschlussprüfung der Runner.

##### 6.3d.4a.4: Gastende ändert die Prüfung, nicht den Besitzer

Vor `connecting` kann der Administrator den Gast stoppen und mit [`--live --stopped`](../reference/ssh-commands.md#if-the-guest-stops-during-live-rejoin) denselben Auftrag erneut prüfen. A muss beide Pfade im Zustand `StandAlone` melden. B muss weiterhin Primary mit Quorum sein. Für Volumes ohne eindeutiges Delta vergleichen die Runner die Inhalte wie beim gestoppten Rejoin. Erst nach erfolgreicher Prüfung darf der Betreiber die Ports öffnen und `--connect` ergänzen.

Die Startidentität bleibt im Auftrag. Der Zusatz `stopped` verlangt Protokoll 2 und eine ruhende VM. Bei Verlust der SQLite-Reservierung liefert Bs Runner den ursprünglichen Startversuch mit den drei Boot-IDs nur zum passenden Auftrag zurück. Der Koordinator prüft den Administrator. Ein anderer Gastprozess kann den Auftrag nicht fortsetzen.

Ab `connecting` bleibt die Freigabe bestehen. Bei Gastende setzt `--live --connect` den Resync ohne Gaststart fort. B prüft auch bei gestopptem Gast, dass kein anderer Kernel-Nutzer ein DRBD-Gerät belegt. Vor jedem einzelnen Verbindungsaufbau bestätigt der Koordinator die Boot-IDs von B und Witness. A prüft den eigenen Boot und die Replikationsrichtung. Der Live-Auftrag verwendet dafür `rejoin-link`. Ältere Peers dürfen nicht beide Pfade mit einem Aufruf öffnen.

Hat A bereits `standby` bestätigt, B den Abschluss aber noch nicht gespeichert, kann A fehlende Pfade nach erneuter Prüfung öffnen. Bei `StandAlone` auf B muss der Betreiber die Ursache auf B klären und den Datenpfad dort wiederherstellen. Ein Bootwechsel oder ungeklärte Rollen blockieren den Abschluss. Kein Schritt überträgt das Startrecht zurück an A.

Im [Clustertest](../../test/qemu/ha_cluster.py) mit DRBD 9.2.21 blieben nach Gaststopp und Rücksetzen beider SQLite-Datenbanken 160 bestätigte Transaktionen erhalten. Im Gegenlauf stoppte der Gast während des Resyncs. Nach Trennung des Datenlinks meldete der Primary für das Ziel je nach Volume `Off/Inconsistent` oder `Off/Outdated`. Diese Zustände erlauben nur die Fortsetzung in der belegten Richtung, niemals den Abschluss. Nach dem Rückwechsel stimmten die Prüfsummen aller 227 bestätigten Transaktionen auf Root- und Datenvolume mit dem externen Journal überein.

#### 6.3d.5: Abnahme im bestehenden Cluster

Den [HA-Cluster](../../test/qemu/ha_cluster.py) ohne `srv-front` in beiden Richtungen testen. Neben 6.9 gelten folgende Kontrollen:

| Fehlerfall | Erwartung |
| --- | --- |
| Solo-Write, verlorenes letztes Ereignis, Witness-Neustart, eine veraltete Disk trotz Quorum | Ohne positiven Aktualitätsnachweis keine Promotion, auch bei gültiger Abschaltprobe. |
| Falscher Management-Knoten oder Asset, alte Challenge, Replay, fehlende Wiederanlaufsperre | Kein Startrecht. Zwei parallele Aufträge und eine verlorene Hook-Antwort lösen höchstens eine Abschaltung aus. |
| Absturz vor und nach Belegverbrauch, Promotion, Besitzspeicherung und Gaststart | Recovery zweimal ausführen. Höchstens ein startberechtigter Host, keine doppelte Außenwirkung, alle bestätigten Transaktionen auf dem freigegebenen Ziel vorhanden. |
| Alte Datenbank auf A, zweite VM mit Gegenrichtung, abgebrochener Resync, divergierende Kopien | Kein Autostart auf A, keine vorzeitige Netzfreigabe, keine überschriebene abweichende Kopie. Nach erfolgreichem Rejoin geplanten Rückwechsel und Backup-Reihe prüfen. |

Die [QEMU-Matrix](../reference/testing.md) umfasst einen Basislauf und acht Varianten je Richtung. Vier Varianten je Richtung führen bis zum Rückwechsel: gestoppt, live und mit Gastende vor oder während des Resyncs. In diesen acht Läufen mit DRBD 9.2.21 fanden die Gäste alle 1.863 nach der Übernahme bestätigten Transaktionen auf Root- und Datendisk wieder. Nach jedem Rückwechsel stimmten die 80 MiB Root und 16 MiB Daten beider VMs auf beiden Hosts überein. Der Vergleich liest die LVs direkt, weil der Seitencache des Backing-Geräts DRBD-Schreibvorgänge nicht zuverlässig abbildet. Die dritte Sicherung blieb in der ursprünglichen Reihe.

Die vier Negativfälle je Richtung enden absichtlich ohne Rückwechsel: Partition mit Solo-Schreibvorgängen, abgetrennte Datendisk, veraltete Datendisk trotz Quorum und Ausfall des neuen Besitzers während des Resyncs. Der Management-Test zählt die Aufrufe eines simulierten Abschalthooks. Der Treiber beendet den QEMU-Prozess separat und wartet auf dessen Ende. Diese Funktionsprüfung ersetzt weder die unabhängige Abschaltung auf Testhardware noch die fünf Wiederholungen je Szenario für die Freigabemessungen aus 6.9.

#### 6.3d.6: Erst den Witness verbinden, dann die Datenhosts

In drei isolierten QEMU-Gästen ließ sich der sporadische Hänger ohne srv reproduzieren. DRBD 9.2.21 übernahm beim späten Witness-Handshake kurz `u_size=0`. Auf dem 36-MiB-Backing sprang die sichtbare Größe von 32.768 auf 73.648 Sektoren und rund 30 ms später zurück. Der Größen-Resync änderte die Bitmap-Generation. Beide Datenkopien waren noch `Inconsistent`, der Resync blieb vor dem Bootstrap bei `PausedSyncS` stehen. Eine spätere Größenmessung allein erkennt das Problem nicht.

1. Beide Datenrunner bestätigen bei `reserve` die Fähigkeit `witness_first`. Fehlt sie, stoppt der Koordinator vor `allocate`. Bereits gesetzte Sperren bleiben erhalten. Vor einem neuen `enable` alle Runner und Dienste aktualisieren.
2. `configure` aktiviert zuerst den Witness. Jeder Datenrunner hängt die neuen Geräte isoliert an und verbindet nur Peer 2. Er bestätigt `configured` erst, wenn der Witness für jedes Volume `Established/Diskless` meldet und der Datenlink noch `StandAlone` ist. Nur in diesem Zwischenschritt erwartet srv fehlendes Quorum und suspendierte I/O. Es gibt kein Schreibrecht.
3. Nach beiden Bestätigungen prüft jeder Runner unmittelbar vor `link` den Zustand und die frischen Generationen erneut. Er journalisiert `linked` nach dem Verbindungsauftrag. Der Koordinator bleibt bis zur Bestätigung aller drei `ready`-Prüfungen bei `configured`. Erst mit Quorum, korrekten Größen und frischen Generationen darf die Quelle den einmaligen Bootstrap ausführen. Ein verlorener Beleg sperrt den Auftrag für die manuelle Klärung.

Im [Stresstest](../reference/testing.md) mit DRBD 9.2.21 durchliefen 100 neue Ressourcen mit je vier Volumes in denselben drei QEMU-Gästen den gesamten Zyklus bis zur Rückkopie und zum Purge. In rund 44 Minuten trat weder der Hänger vor dem Bootstrap noch eine protokollierte Größenänderung nach der ersten korrekten Kapazität auf. Nach `standby` meldete der Witness in Runde 86 einen Timeout beim Zwei-Phasen-Commit. Alle drei Knoten bestätigten anschließend `down`, `retire` und `purge`.

Das Ergebnis gilt für die Ersteinrichtung. Zwei Vorläufe brachen nach dem Bootstrap bei `owned` bzw. `retire` ab. Im ersten protokollierte der Empfänger einen Fehler bei `P_RS_DATA_REPLY`, im zweiten überschritt `retire` sein Zeitlimit. Die Ursache ist offen. Bei paralleler Last verweigerte srv außerdem einen Neustart wegen eines unerwarteten Witness-Zustands. Der Einzeltest `device` B → A bestand anschließend ohne Änderung am Startschutz.

Für bereits beschriebene Replikate bleibt `recover-up` unverändert. In einem getrennten Versuch mit zwei Volumes und 30 Wiederverbindungen kam der Witness jeweils zuletzt. Beide Datenhosts starteten je 15-mal zuerst. Nach jeder regulären Promotion waren beide Schreibmarker lesbar. Die Kernelprotokolle der Datenhosts zeigten keinen erneuten Größenwechsel. Der Versuch deckt weder jede zeitliche Reihenfolge noch laufende Gäste ab.

#### 6.3d.7: Zeitüberschreitungen im Testcluster eingrenzen

Eine Pause von 49 Sekunden auf dem Datenhost während der lokalen Prüfsumme reproduzierte den 45-Sekunden-Fehler bei `retire`. Ohne Pause dauerte die Prüfsumme 331 ms. Eine 21-sekündige Pause des Netzwerkhubs verzögerte die Bestätigung von `owned` auf 22,5 Sekunden. Das erklärt, wie beide Schritte ins Zeitlimit laufen können. Die genaue Ursache der früheren Abbrüche lässt sich daraus nicht ableiten.

Der [Testtreiber](../reference/testing.md) begrenzt parallele Cluster nach CPU und RAM. Er misst die einzelnen Schritte und fragt bei Fehlern alle Gäste unabhängig vom Testnetz über eine zweite serielle Schnittstelle ab. Der reguläre Firecracker-Test trennt die Witness-Verbindung des Besitzers bei intaktem Datenlink. Er prüft die Startsperre und nach Wiederverbindung den Start mit unveränderter Generation und vollständiger Schreibhistorie. Die Zeitlimits und Startregeln in srv bleiben unverändert.

### 6.8. Backups bleiben unabhängig von der Replikation

Nur der Besitzer führt die Backup-Policy aus. Vor Übergabe laufende Sicherungen und Wartung abschließen oder nachweislich abbrechen. Auf B dieselbe Backup-Reihe übernehmen, lokale Delta-Referenzen nicht übertragen. Der erste Lauf liest vollständig über DRBD und nutzt die vorhandenen desync-Indizes, Parts-Grenzen und Store-Treiber. Kein `thin_delta` und kein Snapshot eines ungeprüften Backing-LV. Restore zunächst in eine isolierte neue VM ohne ursprüngliche Netzwerkidentität. Replikation schützt nicht vor versehentlichem Löschen.

Für den ersten Teststand alle Disks bei gestoppter VM gemeinsam sichern. Vor produktiver Freigabe regelmäßige Sicherungen laufender VMs nachweisen: einen konsistenten, unveränderlichen Satz über dem replizierten Gerät erzeugen oder den Betrieb ausdrücklich auf Wartungsfenster begrenzen. Eine kurze Pause mit anschließendem Lesen der wieder beschreibbaren Geräte genügt nicht. Ohne sicheren Aufnahmeweg keine stillschweigende Umstellung bestehender Policies. Die Funktionsmatrix für RAM-Snapshots, Resize, Attach/Detach, `fsck`, Upgrade, Cold Storage, Migration, Restore und Löschen im bestehenden Policy-Test abdecken. Solange eine Operation die Bindung umgehen könnte, vor jeder Änderung mit konkretem Grund ablehnen. Für normale LVM-VMs bleibt der bisherige Umfang erhalten.

### 6.9. Umsetzung und Freigabekriterien

| Etappe | Lieferumfang | Nachweis vor dem nächsten Schritt |
| --- | --- | --- |
| 6.3a | Nur lesende Runner- und Witness-Fähigkeiten, Hostpaar-Konfiguration, `ha plan`, `ha status`, Hilfe und JSON. | Leerer Cluster ohne vorbereitete Ressourcen, fremde Belegungen, fehlendes Volume, falscher Peer, getrennter Link bei beidseitig verbundenem Witness, alte Versionen und fehlende Rechte. Kein Seiteneffekt. |
| 6.3b | Store, Start- und Gerätesperren, automatische Drei-Knoten-Provisionierung, `enable`, `operation`, `disable` und `purge`. | Btrfs, Thin und Thick mit mehreren Disks hin und zurück vergleichen. Gegenläufige Reservierungen, Witness-Ausfall, LV-Tausch, verlorene Bootstrap-Antwort, Teilkopie, veraltete DB und Neustart an jeder Schreibgrenze. Fremde Ressourcen bleiben unverändert, kein zweiter Bootstrap. |
| 6.3c | Direkte Peer-Übergabe, `switch`, `operation`, Boot-Recovery, Backup-Reihe und Restore. | Echter srv-Cluster ohne Frontend, zwei VMs mit gegenläufigen Besitzern, verlorene Antworten, paralleler Start, gestoppte VM, Gastidentität und externe Schreibbelege. |
| 6.3d | Externer Historiennachweis und Fencing-Protokoll zuerst im isolierten Pilot, dann `takeover` und `rejoin`. | Harter Ausfall und vorherige Partition als getrennte Kontrollfälle. Veraltete Disk, Replay, falscher Knoten, abgelaufene Probe, Wiederanlauf und Lücken müssen sperren. Reale unabhängige Abschaltung nur auf freigegebener Testhardware. |
| 6.3e | Betriebshandbuch, Wiederherstellung, Monitoring und gestufte Freigabe. | Lokaler und Offsite-Restore über Directory, SSH und S3, produktionsgerechte Backup-Aufnahme, Ausfallübung und zwei unabhängige Reviews. Erst danach HA für eine einzelne Test-VM freigeben. |
| [6.3f](#63f) | `ha enable` und `ha disable` mit Pre-Copy vorbereiten. | Schreibbelege und Diskvergleich in beide Richtungen, Abbruch an jeder Übergabegrenze, Zeit- und Platzmessung gegen den Offline-Pfad. |

Die Etappen sind interne Lieferstände. Unfertige Mutationen bleiben standardmäßig aus. Einen Ausfalltest mit externer Liste bestätigter Transaktionen und anschließendem Vollvergleich je Disk auswerten. Je Szenario mindestens fünf Durchläufe: Zeit bis Gastbereitschaft, HTTP-Unterbrechung, Replikationslatenz bei `fsync`, Durchsatz mit und ohne Resync sowie Platzbedarf gegen dieselbe lokale LV-VM messen. Abschaltzeit und Bedienzeit separat angeben. Keine RPO- oder RTO-Zusage aus dem einzelnen Pilotlauf ableiten.

Für die [bestehende Teststrategie](../reference/testing.md) `TestHAStateMachine` neben den Migrations- und Volume-Modellen ergänzen. Nach jedem simulierten Absturz Recovery zweimal ausführen. Invarianten: höchstens ein startberechtigter Host, kein Zugriff auf Backing-LVs, kein Start bei unvollständigem Disk-Satz, keine zweite Abschaltung. Mutationstests entfernen gezielt einzelne Sperren. Go-, Race-, QEMU- und Firecracker-Tests einschließlich der unveränderten Nicht-HA-Pfade bleiben Pflicht.

Bei Replikationsverlust, suspendierten I/Os, fehlender Historie und festhängenden Operationen alarmieren. Aggregierte Metriken ohne VM-Namen, Einzelheiten in Status und Audit mit Akteur, Auftrag, Generation und Sperrgrund. Zunächst beide Runner aktualisieren, dann beide Dienste. Ohne passende Fähigkeiten keine Bindung. Vor Downgrade alle Ressourcen kontrolliert lösen und offene Belege klären. Ein älterer Daemon darf keinen Standby als normale VM starten.

### 6.10. Phase 6.3e: Vom Testcluster zur ersten betreuten VM

**Ziel ist die Freigabe einer einzelnen entbehrlichen VM, keine allgemeine Produktionsfreigabe.** Der Betreiber muss einen Alarm einordnen, einen Wechsel sicher abbrechen und die Anwendung auch nach Verlust beider Datenhosts aus einem Backup wiederherstellen können. DRBD entscheidet über laufende Schreibzugriffe. Weder Monitoring noch Backup oder `srv-front` vergeben Startrechte. Übernahme, Rejoin und Rückwechsel bleiben getrennte, manuell ausgelöste Vorgänge.

#### 6.3e.1: Betriebsabläufe und Abbruchgrenzen festlegen

Das [bisherige Runbook](../tasks/drbd-failover.md) beschreibt einen gemeinsamen Btrfs-Hostmount mit zwei Knoten und deaktiviertem Quorum. Es gilt **nicht** für die von srv verwalteten VM-Ressourcen. Die Anleitung separat kennzeichnen und in `docs/tasks/drbd-ha.md` den Drei-Knoten-Betrieb beschreiben. Von der [Konfiguration](../reference/configuration.md), den [SSH-Befehlen](../reference/ssh-commands.md) und dem Dokumentationsindex darauf verweisen. Die SSH-Referenz bleibt die Quelle der Befehlssyntax.

1. Vor Aufnahme auf beiden Datenhosts Versionen, DRBD 9.2.21, Pool- und Thin-Metadatenreserve, Bootdateien, Netzidentität, Backup-Policy und Store-Identität abgleichen. Witness in eigener Ausfalldomäne prüfen. Managementzugang, Zuordnung der physischen Assets, Abschaltsperre und isolierten Boot des Rückkehrers ohne Gastnetz vorab erproben. Bei gemeinsamer Stromversorgung oder gemeinsamer Storage-Abhängigkeit den tatsächlich abgedeckten Ausfall benennen.
2. Pro Ablauf Ausgangslage, ausführenden Knoten, Berechtigung, erwartete Belege, Abbruchpunkt und nächsten sicheren Schritt angeben. `ha plan`, `enable`, `switch`, `recover`, `takeover`, gestoppter und Live-Rejoin einschließlich `--live --stopped`, `disable` und `purge` auf die bestehenden Zustände abbilden. Bei verlorener Antwort zuerst `ha operation` beim annehmenden Host abfragen. Nur dokumentierte Wiederholungen mit derselben Request-ID zulassen.
3. Hostweite Folgen vor Abschaltung auflisten: alle betroffenen VMs, auch normale Gäste, aktive Backups und bewusst gestoppte Dienste. Die Bestätigung der Abschaltung ersetzt keine Prüfung je Ressource. Bei fehlendem Beleg, divergierenden Generationen, unklarer Resync-Richtung oder abgelehnter regulärer Promotion beide Datenstände erhalten und eskalieren. Kein Force, kein automatischer Rückwechsel, keine manuelle Änderung der Runner-Journale.

**Abnahme:** Eine zweite Person führt die Anleitung im isolierten Cluster ohne Kenntnis des Testtreibers aus. Sie erkennt im Gegenversuch, dass ein laufender Gast mit zwei aktuellen Datenkopien trotz fehlendem Witness weiterarbeiten kann, ein neuer Start aber gesperrt ist. Keine Anleitung darf zur Umgehung dieser Sperre führen.

#### 6.3e.2: Status, Alarmierung und Audit aus denselben Beobachtungen ableiten

Die vorhandene DRBD-Inventur, lokale HA-Aufträge und [Backup-Termine](../../internal/service/backup_schedule.go) auswerten. Die Einordnung im Service gemeinsam für Status und Metriken testen. Keine zweite Zustandsmaschine und kein schreibender Recovery-Aufruf beim Lesen. Die Startprüfung im Runner bleibt unabhängig und prüft unmittelbar vor dem Start erneut.

| Beobachtung | Reaktion des Betriebs | Gegenprobe |
| --- | --- | --- |
| Unvereinbare Rollen oder Startbelege, suspendierte I/O, fehlendes Quorum auf dem aktiven Gerät, falsche Resync-Richtung | Sofort alarmieren, Änderungen stoppen, beide Sichtweisen sichern | Partition, alte SQLite-Kopie, zweiter Ausfall beim Rejoin |
| Datenkopie fehlt, Witness fehlt oder eine Disk fällt aus | Verlust der Redundanz getrennt von Startfähigkeit und laufender I/O anzeigen | Nur Datenlink bzw. nur Witness trennen, einzelnes Volume abziehen |
| Resync läuft oder Auftrag wartet auf Bestätigung | Phase, Alter, letzten Fortschritt und verbleibende KiB je Volume anzeigen. Bei Stillstand alarmieren, nicht bei bloßer Dauer | Gedrosselter Resync mit und ohne Fortschritt, verlorene Antwort |
| Inventur fehlt, ist veraltet oder unvollständig | Zustand unbekannt melden, letzten Erfolg mit Alter ausgeben. Fehlende Messwerte nie als null interpretieren | Runner stoppen, Peer isolieren, Messquelle ausfallen lassen |
| Sicherung oder Restore-Test überfällig | Fälligen Slot, Wartungsbedarf und letzten bestätigten Erfolg unterscheiden | Laufender Besitzer, unerreichbarer Store, beschädigter Chunk |

Den bestehenden [Prometheus-Endpunkt](../../internal/service/metrics.go) erweitern. Nur lokale, zeitlich begrenzte Abfragen, keine synchronen SSH-Abfragen zu Peers im Scrape. Bei Ausfall der HA-Inventur andere Metriken weiterliefern und die fehlende Beobachtung separat melden. Nur feste Kategorien wie Rolle, Phase und Grund als Labels. VM-Namen, Request-IDs und Generationen gehören in den geschützten Status und das Audit. Keine Schlüssel, Proof-Inhalte oder Dump-Ausgaben protokollieren. Ereignisse außerhalb beider Datenhosts aufbewahren. Ein fehlender Scrape ist selbst ein Alarm.

**Abnahme:** Mit kontrollierter Uhr frische, fehlende und veraltete Daten sowie legitime Wartephasen testen. Alarmregeln mit den realen Übergängen aus `ha-cluster` abgleichen. Für jede kritische Meldung einen Runbook-Einstieg und eine Entwarnungsbedingung angeben. Warnfristen für Stillstand und Poolreserve erst nach Messung auf dem Zielsystem festlegen.

#### 6.3e.3: Wiederherstellung unabhängig vom ursprünglichen Besitzer nachweisen

Vier Wege getrennt prüfen. Ein lokales VM-Backup vor der Bindung ist kein aktuelles Backup der laufenden HA-VM. Ein Directory-Store ist ein Ziel des Offsite-Formats und nur dann ausfallsicher, wenn sein Speicher unabhängig von beiden Hosts ist.

| Weg | Versuch | Freigabekriterium |
| --- | --- | --- |
| Lokales VM-Backup | Sicherung vor `enable` und neu nach `disable` auf entbehrlichen, ungebundenen Instanzen zurückspielen | Jeweilige historische Daten stimmen. Kein In-place-Restore in eine aktive Bindung. `purge` nur nach neuer verifizierter Sicherung |
| Directory | Lokales Verzeichnis für Einzelrestore und tatsächlich gemeinsam verfügbares Archiv für Besitzerwechsel testen | Gleicher Pfad auf zwei getrennten Disks genügt nicht. Falsche Store-ID oder fehlender Mount blockiert die betroffene Aktion |
| SSH | Bestehenden `srv-store`-Test erweitern. Verbindung während Upload, Veröffentlichung und Restore trennen | Nur vollständige Backups sichtbar. Nach unklarer Antwort denselben Slot nachschlagen, keine zweite Veröffentlichung |
| S3 | Gateway aus `test/qemu/backup.sh` im isolierten Testnetz nutzen. Fehlendes Objekt, falsche Berechtigung und unterbrochenes Lesen simulieren | Defekte Sicherung fällt beim Restore-Test auf. Vorherige gültige Sicherung bleibt nutzbar |

Den [Runner-Stream](../../internal/vmrunner/ha_backup.go), die [HA-Aufnahme](../../internal/provision/ha_offsite.go) und bestehende Store-Treiber verwenden. Gemeinsamen Prüffall in `test/qemu/ha_cluster.py` je Transport wiederholen, ohne die gesamte Ausfallmatrix pro Store zu vervielfachen. Vor und nach `switch` sowie nach `takeover` dieselbe Backup-Reihe, genau einen Herausgeber pro Slot, Retention und fällige Restore-Tests prüfen. Der Standby darf weder sichern noch ausdünnen. Gleichzeitige Übergabe, Rejoin, Abbruch und Neustart dürfen keinen unvollständigen Satz veröffentlichen.

**Abnahme:** Für jeden Store zuerst `backup restore-test`, dann auf einem frischen, vom ursprünglichen Cluster getrennten Host unter neuem Namen wiederherstellen. Root, angeschlossene und abgehängte Volumes, Größen, Zuordnung und Prüfsummen vor dem ersten Boot vergleichen. Btrfs-Images, Thin und Thick als Ausgangs- und Zieltypen abdecken. Keine HA-Bindung oder übernommene Netzwerkidentität, kein Autostart. Gastzugänge und eingebettete Anmeldedaten vor dem isolierten Start bereinigen. Datenbank hochfahren und extern bestätigte Transaktionen bis zum Sicherungspunkt prüfen. Restore-Zeit bis zur nutzbaren Anwendung messen.

**Ergebnis 6.3e.3:** Alle drei [Restore-Läufe](../reference/testing.md) mit DRBD 9.2.21 und Firecracker bestanden. Nach dem Wechsel A → B und der Notübernahme B → A blieb es bei einer Veröffentlichung pro Zeitfenster. Nach 31 simulierten Tagen entfernte der Scheduler die alten planmäßigen Sicherungen und prüfte den neuen Stand. Beim Import waren beide Datenhosts und der Witness ausgeschaltet.

| Ziel der Sicherung | Root vor HA → nach Import | Vom Import bis zur geprüften SQLite-Transaktion im letzten Lauf |
| --- | --- | ---: |
| Gemeinsames Verzeichnis über 9p | Thin → Thick | 10,937 s |
| SSH mit `srv-store` | Btrfs → Thin | 11,347 s |
| S3 mit VersityGW | Thick → Btrfs | 8,318 s |

Die Uhr startete nach `backup restore-test`. Der Vergleich aller 120 MiB vor dem Boot, der Gaststart und die SQLite-Prüfung zählen mit. Neben der 80-MiB-Rootdisk wechselte das angeschlossene Datenvolume (16 MiB) von Thin auf Thick und das abgehängte Archiv (24 MiB) von Thick auf Thin. Alle drei vor der Sicherung bestätigten Transaktionen waren vorhanden. Die Zeiten gelten für das isolierte Testnetz, nicht als Zusage für große Datenbanken oder externe Cloud-Ziele.

Der lokale Test stellte die Stände vor `enable` und nach `disable` getrennt wieder her. Während der Bindung blieb der Restore gesperrt. Bei fehlendem Mount oder falscher Store-ID scheiterte der Wechsel vor der Übergabe. Nach verlorener SSH-Bestätigung fand der neue Dienst dieselbe Backup-ID wieder. Ein unterbrochener Upload veröffentlichte keinen Teilsatz. Bei fehlendem S3-Index blieb der ältere Stand lesbar.

Der abgebrochene SSH-Import hinterließ weder eine VM noch ein Instanzverzeichnis oder zusätzliche LVs. Der zweite Import unter demselben Namen gelang. Beim S3-Absturz vor der Manifestveröffentlichung blieb die Sperre bestehen. Erst nach Verbindungsende und Abschalten aller Clusterknoten entfernte der Test die Sperre im isolierten Gateway. Der neue Host fand genau die beiden zuvor vollständigen Sicherungen und prüfte beide erfolgreich.

#### 6.3e.4: Live-Snapshot mit kurzer Schreibpause

**Entscheidung C: Der aktuelle Primary ist die Standardquelle für Live-Backups.** srv erstellt auf dem Besitzer einen gemeinsamen Satz nativer LVM-Snapshots unter DRBD. Die VM läuft weiter, Firecracker behält seine direkten DRBD-Geräte. Eine Sekunde zwischen extern bestätigten Schreibtransaktionen ist ein Richtwert, auch beim Abbau. Gesichert werden Disks, kein RAM. Upload und Prüfung dürfen länger dauern.

Der Primary koordiniert Gast und Geräte lokal. Der Standby muss bei einer Notübernahme weder einen laufenden Backup-Job übernehmen noch auf dessen Abbau warten. Dafür trägt der aktive Host die Leselast und das Risiko knapper Poolreserven. Eine Aufnahme auf dem Secondary würde einen verteilten Freeze und eine Entscheidung bei verlorener Peer-Antwort erfordern. Auch dann kann langsame I/O über Protokoll C den Primary bremsen. Kein automatischer Wechsel der Quelle. Den Secondary erst neu bewerten, wenn reale Uploads trotz Drosselung die Anwendung zu stark beeinträchtigen.

Der gestoppte Direktstream bleibt Kontrollfall und einziger freigegebener Aufnahmeweg. Kein automatischer Gaststopp bei einem Fehlschlag. Der lokale Vollscan vor dem Neustart (B) entfällt als Voraussetzung: 100 GiB bei 500 MiB/s erfordern schon 204,8 Sekunden Lesezeit. Der Versuchsaufbau ändert weder produktive Geräte noch CLI, Policy oder Archivformat. RPO und Wiederherstellungszeit bleiben eigenständige Freigabekriterien.

##### 6.3e.4.1: Native LVM-Snapshots auf beiden Replikaten

**Beide Replikate kommen für einen nativen Snapshot infrage.** Der erste Versuch mit fester Reihenfolge ergab auf dem Thin-Primary einmal 1.112 ms zwischen zwei Schreibbestätigungen. Daraus lässt sich kein genereller Vorteil des Secondary ableiten.

Der [Pilot](../../test/qemu/drbd_snapshot.py) verwendet zwei QEMU-Datenhosts, einen diskless Witness und DRBD 9.2.21 mit Protokoll C. Firecracker öffnet die DRBD-Geräte direkt mit Async und Writeback. Ein [kooperierender Gast](../../test/qemu/drbd_snap_guest.go) bestätigt eine Transaktion erst nach SQLite-Commit (`synchronous=FULL`) auf Root und `fsync` des passenden RAW-Eintrags. Er stoppt seinen Schreiber, synchronisiert RAW und das Root-Dateisystem, friert Root ein und flusht das Root-Gerät unter Watchdog-Schutz. Der Treiber vergleicht die Freeze-ID, Sequenz und den Zufallswert mit dem Auftrag und der letzten externen Bestätigung. Erst dann erzeugt der gewählte Host nacheinander drei schreibgeschützte LVM-Snapshots und der Gast taut wieder auf. Kein `drbdadm suspend-io`, kein Wechsel offener Geräte, kein zusätzlicher permanenter Mapper.

`drbd-vm --live-snapshot 50 --snapshot-large` misst jede Kombination zweimal mit je 50 Zyklen. Im zweiten Durchgang beginnt der Secondary. Jede Serie startet mit einem frischen Cluster und dünn belegten Backing-LVs von 16/64/20 GiB. Nur bei diesen neuen, beidseitig leeren Testdisks überspringt der Pilot den initialen Vollabgleich. Das Gastdateisystem ist 64 MiB groß. Die dritte Disk bleibt abgehängt. Der Gast schreibt nach jeder Bestätigung sofort weiter oder wartet 100 ms. Der Treiber beobachtet die Bestätigungen über einen separaten seriellen Kanal außerhalb des Clusters. Die Messung enthält auch die Verzögerung des Beobachters. Die Gastuhr dient als Gegenprobe.

Der Treiber wartet nach dem Auftauen, dem Lesen und dem Abbau jeweils auf eine neue Bestätigung. Mit `--logs` bleiben die Zeitgrenzen und alle ACKs in `*.timings.log` erhalten. Der Bericht zählt alle Lücken ab einer Sekunde, auch außerhalb des Freeze. Sie allein lassen den Test nicht scheitern. Ein Watchdog-Abbruch beendet den Normaltest nach dem Aufräumen sofort.

Die 800 Zyklen erfassten 6.347 Transaktionen ohne Watchdog-Abbruch. Zwei ACK-Lücken erreichten eine Sekunde, beide beim Schnitt auf dem Thin-Primary. Alle Zeiten in ms. Median, p95 und p99 beziehen sich auf die 100 Schnitte pro Zeile. Die beiden Maxima umfassen jeweils die ganze Serie. Die letzte Spalte zeigt die längste ACK-Lücke während des Abbaus, nicht die Laufzeit von `lvremove`.

| LVM | Aufnahme | Pause nach ACK | Median | p95 | p99 | Max. Lauf 1 / 2 | Max. Abbau |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Thin | Primary | 100 | 618 | 744 | 855 | 1.396 / 855 | 241 |
| Thin | Secondary | 100 | 600 | 690 | 718 | 687 / 774 | 437 |
| Thin | Primary | 0 | 599 | 654 | 910 | 910 / 1.045 | 309 |
| Thin | Secondary | 0 | 578 | 622 | 696 | 637 / 764 | 348 |
| Thick | Primary | 100 | 582 | 655 | 684 | 713 / 664 | 320 |
| Thick | Secondary | 100 | 568 | 662 | 700 | 700 / 702 | 485 |
| Thick | Primary | 0 | 565 | 617 | 645 | 645 / 712 | 354 |
| Thick | Secondary | 0 | 560 | 656 | 747 | 827 / 656 | 189 |

Quellhash der Messläufe: `7503b76d6c1b5de4617513221b6f65b8ad434226f28085e499953e4687ec3303`. Der damalige Treiber meldete nach allen 16 Serien wegen der beiden Ausreißer einen Fehler. Die neue Auswertung zählt sie anhand derselben Rohdaten. Die Messung beschreibt einen einzelnen synchronen Schreiber. Auf Thick hatte der Primary unter Dauerlast das niedrigere Maximum, auf Thin der Secondary.

**Restore:** `drbd-vm --live-snapshot 5` prüfte 80 Aufnahmen mit 128/64/32 MiB großen LVs. Der [Testhost](../../test/qemu/drbd-snapshot.sh) kopierte nur die von DRBD gemeldeten Nutzsektoren und verglich alle 240 SHA-256-Prüfsummen mit einem zweiten Lesevorgang. Nach dem Löschen der Snapshots startete er jeweils eine eigene Firecracker-VM aus den Kopien. Alle 80 Starts bestätigten SQLite-Integrität, übereinstimmende Journale und genau die Sequenz und den Zufallswert des Freeze. Der Host prüfte die abgehängte Disk separat. Die längsten ACK-Lücken betrugen 771,4 ms bei der Aufnahme, 519,4 ms beim Lesen und 270,6 ms beim Abbau.

**Ausfälle:** `drbd-vm --snapshot-faults primary` und `--snapshot-faults secondary` bestanden je 14 Prüfungen auf Thin und Thick. Der Gast taute nach einem Prozessabbruch vor dem ersten und nach jedem der drei Snapshots jeweils selbst auf. Der Watchdog greift zwei Sekunden nach dem Freeze. Ein fehlendes zweites Quell-LV und ein Lesefehler nach 4 KiB auf der zweiten Disk verhinderten jeweils die Restore-Freigabe. Nach dem Abbau prüfte der Test sowohl das LVM-Inventar als auch die aktiven Mapper.

Die weiteren Fälle waren ein Gastabbruch ohne Snapshot als Kontrolle, ein offener Leser, Witness-Neustart, Datenlinkverlust mit Resync, Quorumverlust, Gastabbruch mit Snapshot, voller Thin-Pool bzw. ungültiger Thick-Snapshot, Standby-Ausfall mit Neustart und vollständigem Replikatvergleich sowie Primary-Ausfall mit regulärer Promotion nach bestätigtem Prozessende. Bei vollem Thin-Pool musste der Test den Pool erweitern. Vor der Aufnahme zählt die freie Kapazität auf dem jeweiligen Host: Nach dem initialen Abgleich waren auf dem Secondary schon 224 MiB belegt.

**Wiederanlauf:** Bei allen 16 Wiederanläufen verglich der Treiber jede vollständig empfangene ACK-Zeile mit der Sequenz und dem Zufallswert beider Journale. Erst nach dem Abgleich darf der Gast einen einzelnen unbestätigten SQLite-Eintrag mit fehlendem oder unvollständigem RAW-Sektor zurücknehmen. In zwei Fällen enthielten beide Journale bereits einen zusätzlichen vollständigen Eintrag. Der Gast behielt ihn. Die Ausfälle beenden Prozesse, sie simulieren keinen physischen Stromverlust.

**SQLite-Kontrollfall:** Im DELETE-Modus mit `synchronous=FULL` enthielt RAW nach einem harten Gastabbruch ohne Snapshot bereits Satz 7, SQLite erst Satz 6. Die siebte ACK-Zeile war unvollständig. Das belegt keinen Verlust einer extern bestätigten Transaktion. Die Ausfallmatrix verwendet deshalb `synchronous=EXTRA`, das nach dem Löschen des Rollback-Journals auch das Verzeichnis synchronisiert. Die Zeit- und Restore-Serien verwendeten weiter `FULL` mit koordiniertem Freeze.

**Offen vor einer Freigabe:** Der Versuch startet eine separate VM auf dem Aufnahmehost, keinen unabhängigen Restore-Host. Die großen LVs dienten ausschließlich zur Zeitmessung. Hohe Belegung, parallele Last, ein Upload über die echten Stores, Publikationssperren bei konkurrierenden srv-Operationen und Wiederanlauf des srv-Dienstes mit dauerhaftem Auftragsbeleg erfordern eigene Tests. Der Pilot enthält keinen produktiven Koordinator. Er beendet den Aufnahmeprozess zwischen LVM-Aufrufen, nicht mitten in einer LVM-Metadatenänderung.

##### 6.3e.4.2: Besitzer prüfen und Aufnahme reservieren

[srv](../../internal/provision/ha_offsite.go) und [Runner](../../internal/vmrunner/ha_live_backup.go) prüfen den laufenden Primary über `/vm/ha-backup-live-v1`. Der [gestoppte Pfad](../../internal/vmrunner/ha_backup.go) nutzt weiterhin `O_EXCL` und `/vm/ha-backup-v1`.

Beim Upgrade auf allen Hosts zuerst den Runner aktualisieren. Fehlt die HA-Bindung in SQLite, muss der Runner bestätigen, dass für den Namen keine Startsperre vorliegt. Das gilt auch nach dem Entfernen der HA-Konfiguration. Sonst könnte eine Datenbankkopie von vor der HA-Aktivierung veraltete lokale Images als aktuelle Sicherung ausgeben. Mit einem alten Runner blockiert srv deshalb auch neue Offsite-Backups gewöhnlicher VMs.

| Zustand beim Auftrag | Verhalten nach Freigabe |
| --- | --- |
| Laufender, gesunder Besitzer mit freigegebenem Gast-Helfer | Manuell `ssh srv backup create NAME --store STORE --freeze --wait`, automatisch bestehende Policy mit `freeze: true`. Beide verwenden denselben Primary-Pfad. |
| Laufend ohne expliziten Freeze, alter Runner/Helfer, unbekannter Schreiber | Vor dem Eingriff ablehnen. Grund und fälligen Slot anzeigen. Kein automatisches Stoppen, kein unkoordinierter Snapshot. |
| Nachweislich gestoppter Besitzer | Ohne Freeze bisheriger Direktstream. Explizites `--freeze` bleibt ein Fehler. Bei einer Live-Policy den manuellen Direktstream für Wartung nutzen, keinen geplanten Slot vortäuschen. |
| Standby, unklarer Besitz, Rejoin, Resync, fehlendes Quorum oder degradierter Verbund | Keine Live-Aufnahme. Automatischen Slot offen lassen und bei nächster Gelegenheit erneut prüfen. Keine Retention als Folge eines Fehlversuchs. |

**Bestehende Bindungen:** [haBackupPolicy](../../internal/provision/ha_policy.go) akzeptiert `freeze` nur mit explizitem `--ha-v1`-Hook. Die [Policy-Prüfsumme](../../internal/offsite/policy.go) umfasst auch Freeze-Einstellung und aufgelösten Hook. Bei bestehenden VMs den gebundenen Hash unverändert lassen und zuerst manuell testen. Nicht einfach `freeze` in der aktiven Policy umstellen: Ein anderer Hash kann die Übergabe verhindern. Bis zu einer expliziten, beidseitig bestätigten Neubindung bleibt der bisherige Zeitplan bestehen.

Vor dem Store-Zugriff prüft srv Instanz, Serie, Topologie, Besitzer, Boot, Generation und Konfiguration. Der Runner verlangt `completed/owned` auf Dienstseite und bestätigt den lokalen Besitzer anhand seines Journals und des Startbelegs. Wie beim [Live-Rejoin](../../internal/vmrunner/ha_live_devices.go) prüft er Prozess, Jail, offene Geräte, Disksequenzen und Claims, einschließlich abgehängter Volumes. Anders als beim Rejoin müssen beide Datenkopien auf allen Volumes `UpToDate` sein. Für jedes Volume muss DRBD beim zweiten Datenhost ausdrücklich `out-of-sync:0` melden. Fehlender Witness, I/O-Sperren und RAM-Zustand schließen die Aufnahme aus.

[runOffsite](../../internal/service/offsite.go) sperrt die Instanz vor dem Store. Im internen Aufnahmeweg prüfen Dienst und Store die Policy, Store-UUID und den Slot vor dem Dump. Nur ein neues Manifest führt zum Capture-Callback. Dort prüft srv die Bindung erneut. Der Runner sperrt zuerst die Ressource, dann den VM-Namen und wiederholt die Besitzerprüfung. Parallele Reservierungen scheitern sofort an der Ressourcensperre.

Der Runner schreibt `backup-v1.json` im Ressourcenverzeichnis vor der Bestätigung von `reserved`. Der Beleg enthält Auftrag, Serie, Store-ID, Policy-Hash, Slot, Manifest-ID, Besitzer, Disk-Reihenfolge, Anschlussstatus, Nutzgrößen, VG- und Origin-UUIDs sowie die vorgesehenen Snapshot-Namen und Tags. Die HA-Generation bleibt unverändert. Die Reservierung endet mit der Verbindung oder nach spätestens einer Minute. Nach einem Absturz darf der nächste Auftrag unter beiden Sperren einen verwaisten `reserved`-Beleg verwerfen, weil in dieser Phase noch kein LV entstehen kann. Eine reine Prüfung ändert den Beleg nicht. Unbekannte Zustände blockieren die Aufnahme. Ab 6.3e.4.3 muss der Runner vor jeder LV-Anlage die Absicht dauerhaft schreiben und danach die LV-UUID ergänzen.

##### 6.3e.4.3: Gast koordinieren und native Snapshots anlegen

Der [Aufnahmeweg](../../internal/provision/ha_capture.go) liefert den bestätigten Aufnahmezeitpunkt erst nach dem Abbau. Ohne Leser verwirft er den Satz nach dem Auftauen.

Der [Runner](../../internal/vmrunner/ha_capture.go) hält die Reservierung über eine einzige Verbindung zu `/vm/ha-capture-v1`. Er prüft die [Kapazität](../../internal/vmrunner/ha_capture_lvm.go) vor und nach dem Freeze. Zusätzlich zu offenen Zusagen, möglichen Thin-Schreibvorgängen und vollständigem Überschreiben der geschützten Disks bleiben mindestens 10 % des freien Platzes oder 16 MiB frei, je nachdem, welcher Wert größer ist. Überbuchte Thin-Pools können deshalb auch bei geringer aktueller Belegung abgelehnt werden.

Beispiel für den Aufruf **im Gast** durch einen vertrauenswürdigen Hook: `srv-backup-freeze --ha-v1 alpha @root=/ db=/db log=raw:/usr/local/sbin/log-writer`. Die Reihenfolge entspricht den angeschlossenen ganzen Virtio-Disks ab `/dev/vda`. Abgehängte Volumes fehlen im Gastdialog, gehören aber zum Snapshot-Satz. Der [Helfer](../../cmd/srv-backup-freeze/ha_linux.go) prüft Name, MAC, Größen und Mounts. Der lokale RAW-Hook muss bei `freeze /dev/vdc` den Schreiber stoppen, alle ausstehenden Schreibvorgänge abschließen und nach `fsync` genau `FSYNCED` mit Zeilenumbruch ausgeben. `thaw /dev/vdc` muss auch nach einem fehlgeschlagenen Freeze wiederholbar sein und `THAWED` bestätigen. Beide Aufrufe müssen erfolgreich enden.

Der Host startet den Hook nur, wenn `--ha-v1` als eigenes Argument in `freeze_command` steht. Nach `READY` erzeugt er für `FREEZE` und später für `THAW` jeweils eine neue UUID. Der Gast muss sie zusammen mit Auftrag und Sitzung bestätigen. So kann der Hook keine gültige Antwort vorab liefern.

Der Runner setzt für den Schnitt eine Frist von zwölf Sekunden. Bei Abbruch versucht der Host noch bis zu fünf Sekunden lang, den Gast über die bestehende Verbindung aufzutauen. Unabhängig davon löst der Wächter im Gast bei Verbindungsverlust oder nach 15 Sekunden die Sperren. Das ersetzt keine reguläre Bestätigung. Diese Fristen begrenzen weder einen festhängenden Kernelaufruf noch die Dauer des anschließenden Abbaus. Bei einem ungeklärten Zustand gilt die [Ausfallmatrix](../tasks/drbd-ha.md#ausfall-und-abbruchmatrix).

1. **Platz vor dem Freeze sichern.** Alle Aufträge je Pool gemeinsam rechnen. Bei Thin freie Datenblöcke und Metadaten, andere Reservierungen, Wachstum während Abbruch und Abbau sowie Betriebs- und Resync-Reserve berücksichtigen. Bei Thick freie VG-Extents für alle COW-LVs und Reserve prüfen. Für die erste Freigabe konservativ bis zum vollständigen Überschreiben der geschützten Bereiche einschließlich Verwaltungsaufwand planen. Ohne belastbare Reserve ablehnen. Reservierung bis zum bestätigten Abbau halten. Kein automatisches Erweitern des Pools.
2. **Gast vorbereiten.** [srv-backup-freeze](../../cmd/srv-backup-freeze/main_linux.go) und [freezeGuest](../../internal/provision/offsite.go) um einen ausdrücklich ausgehandelten HA-Modus ergänzen. Den bisherigen Dialog für normale VMs behalten. Über den vertrauenswürdigen `freeze_command` vorab Verbindung, Auftrag, Gastidentität und vollständige Zuordnung der angeschlossenen Disks prüfen. Fehlende, doppelte oder nicht unterstützte Zuordnungen ablehnen. Keine beliebigen Gastbefehle aus dem Backup-Auftrag.
3. **Gemeinsamen Schnitt herstellen.** Unabhängigen Thaw-Wächter im Gast vor der ersten Sperre scharf schalten. Er muss auch bei Tod des Helfers und Verlust der SSH-Verbindung funktionieren. RAW-Schreiber ausdrücklich anhalten, ausstehende I/O abschließen und `fsync` bestätigen. Jedes Dateisystem genau einmal einfrieren, Root zuletzt, betroffene Geräte danach flushen. Nur ein vollständiger, auftragsgebundener `FROZEN`-Beleg erlaubt die Aufnahme. `fsfreeze` allein genügt weder für RAW noch als Zusage für Anwendungskonsistenz. Eine Firecracker-Pause allein belegt keinen I/O-Abschluss.
4. **Alle Disks festhalten.** Der Runner prüft die Reservierung erneut und legt auf dem lokalen Primary nacheinander schreibgeschützte native Thin- bzw. Thick-Snapshots der Backing-LVs an. Root zuerst, danach alle Volumes aus `HARequest`, auch abgehängte. Origin, UUID, Größe, Status und Leseschutz des gesamten Satzes prüfen. Die [Gruppenaufnahme](../../internal/vmrunner/block_snapshot_group.go) für gemeinsame Handles und Teilabbau nutzen, ohne normale Blockzugriffe auf HA-LVs zu erlauben. Kein `drbdadm suspend-io`, `resume-io`, Merge oder Eingriff in die Replikationsrichtung.
5. **Sofort auftauen.** Nach dem letzten Snapshot Aufnahmezeit und Satz bestätigen. Bei jedem Ausgang in umgekehrter Reihenfolge auftauen und Schreiber freigeben, unabhängig vom abgebrochenen Client-Kontext. Nur ein passendes `THAWED` nach regulärem `THAW` erlaubt den Upload. Der Wächter muss einen eigenen Ablauf eindeutig von einem regulären Thaw unterscheiden. Bei Ablauf, unklarer Antwort oder Teilaufnahme den ganzen Satz verwerfen. Kein Store-I/O, Dump, Hashing oder Vollscan in der Schreibpause. Die Schutzfrist ist unabhängig vom Richtwert für die Schreibpause.

Abnahme in QEMU mit dem produktiven Helfer statt nur dem Pilotgast: Prozess und Verbindung an jeder Grenze abbrechen, verspätete und fremde Antworten einspeisen, fehlgeschlagene Flushes, RAW ohne Schreiberbestätigung, offene Leser und Teilanlagen prüfen. Ein unbestätigter Thaw löst einen Alarm aus und sperrt weitere Aufnahmen. Ein fehlender Beleg ist nie ein Erfolg.

##### 6.3e.4.4: Offsite-Stream und Veröffentlichung absichern

**Manuelle Live-Backups** laufen über `backup create NAME --store STORE --freeze --wait`. Der [Runner](../../internal/vmrunner/ha_capture_stream.go) prüft vor und nach dem Stream sowie alle zwei Sekunden während der Übertragung die Besitzerbindung, DRBD, Snapshots und Reserven. Eine Prüfung hat 15 Sekunden Zeit. Ein blockierter Socket-Schreibvorgang hat eine Minute Zeit. Seit 6.4.2 endet der Stream je nach Prognose 30 bis 120 Minuten nach dem Schnitt, für die Abbaubestätigung bleibt eine eigene Minute. Festhängende Kernelaufrufe können die tatsächliche Freigabe verzögern. Die Fristen erlauben keinen erzwungenen Abbau.

Vor der Veröffentlichung speichert srv `state/ha-publish-<scope>.json` für das Paar aus Store und Serie. Nur ein bytegenau zurückgelesenes Manifest bestätigt den Auftrag. Nach einem SSH-Verbindungsabbruch prüft srv die gleiche Manifest-ID einmal unter einer neuen Sperre, ohne erneut zu schreiben. Bleibt der Ausgang unklar, meldet srv die ID und sperrt lokal weitere Aufnahmen dieser Serie im selben Store bis zum Abgleich.

Die Aufnahme liefert dem vorhandenen [HA-Writer](../../internal/provision/ha_offsite.go) dieselbe geordnete Folge von Nutzdaten wie der gestoppte Stream. Ein interner Live-Auftrag muss Reservierung, vollständigen Satz, bestätigtes Auftauen und Abschluss unterscheiden. Vor dem Thaw keine Disk lesen. Für den Stream Auftrags-ID und einmalige Nonce prüfen. Nur aus den gepinnten Snapshot-Geräten lesen, exakt `Set.Sizes[i]` Bytes ab Offset null. Die Größen aus der DRBD-Bindung gegen die tatsächlich exportierten Größen prüfen. Niemals interne DRBD-Metadaten am Ende des LV, das laufende Origin oder einen anderen Satz verwenden.

`CreateOffsite` behält zunächst `Incremental=false` und `ImageMode=full`. Vollständig lesen, vorhandene Deduplizierung, Indexgrenze, Parts-Fallback, Verschlüsselung und transportabhängige Limits nutzen. Kein lokales Vollimage. `thin_delta` erst separat mit HA-sicherer Herkunft der Basis über Besitzerwechsel prüfen. `dump_command` läuft weiterhin vorher und hat einen eigenen Zeitpunkt. Für das Disk-Manifest die bestätigte Aufnahmezeit verwenden, nicht den Beginn des Dumps oder das Upload-Ende.

Während des Streams überwacht der Runner unabhängig vom Fortschritt des Store-Writers die Poolreserven, COW-Gültigkeit, Besitzerbindung und DRBD-Gesundheit. Bei kritischer Reserve, ungültigem Snapshot, Abbruch oder blockiertem Transport den Stream beenden, auch bei vollem Schreibpuffer. Leser schließen, Endstatus prüfen und eigene LVs geordnet entfernen. Erst nach bestätigtem Abbau per LVM- und Mapper-Inventur den Abschlussbeleg senden. Fehlende Bytes oder Nonce verhindern das Manifest. Drosselung und maximale Haltezeit so bemessen, dass genug Zeit zum Abbau bleibt.

In [CreateSeries](../../internal/offsite/store.go) nach `writer.finish`, Synchronisation und Präsenzprüfung unmittelbar vor `publish` unter Store-Sperre eine letzte Freigabe für den Live-Auftrag einbauen. Besitzer, laufende VM, Generation, Abschlussbeleg, Policy, Slot und Store-ID erneut bestätigen. Keine zweite Implementierung der Store-Logik. Die lokale Prüfung und ein externer Schreibvorgang sind nicht atomar. Bei verlorener Antwort den Ausgang anhand der gespeicherten Manifest-ID und Bindung klären, auch für manuelle Aufträge ohne Slot.

##### 6.3e.4.5: Wiederanlauf, HA-Vorrang und Betrieb

Der [Runner](../../internal/vmrunner/ha_backup_recovery.go) gleicht die lokalen LVs unabhängig von SQLite ab. Bei `capturing` ohne bestätigte Gastfreigabe braucht er den Nachweis, dass der alte Gast beendet ist. Ein Timeout reicht nicht. Der [Dienst](../../internal/provision/ha_offsite.go) prüft unter der Store-Sperre die Manifestdaten und den SHA-256-Wert der tatsächlich übertragenen Bytes. Die Prüfung läuft beim Start unabhängig von der Notübernahme und vor einer neuen Aufnahme derselben Serie. Alte Belege ohne Prüfsumme bleiben gesperrt. Der [Scheduler](../../internal/service/backup_schedule.go) prüft die vorhandenen Slots auch nach einem Besitzerwechsel, ohne einen neuen Freeze auszulösen.

| Dauerhafter Stand | Erlaubter nächster Schritt und Verhalten nach Abbruch |
| --- | --- |
| `reserved` | Nur der passende Boot und Auftrag darf den Freeze beginnen. Nach Neustart keine alte Sitzung fortsetzen. |
| `capturing` | Vor dem ersten Freeze speichern. Bei Teilanlage oder unklarem Thaw zuerst Gastfreigabe klären, dann eigene LVs abgleichen. Niemals aus vorgefundenen LVs veröffentlichen. |
| `streaming` | Nur nach vollständigem Satz und bestätigtem Thaw. Bei Prozessverlust keine Fortsetzung aus einem alten Stream. Aktiven Leser feststellen, abbrechen und abbauen. |
| `cleanup_pending` | Nachweislich eigene Reste erneut entfernen. Bei offenem Leser, falscher UUID oder unklarem Zustand alarmieren, niemals erzwungen entfernen. Keine erneute Aufnahme oder geplante Übergabe bis zur Klärung. |
| `publishing` | Vor dem Manifest-Schreiben dauerhaft markieren. Nach unklarer Antwort unter Store-Sperre die exakte Generation prüfen. Bei ungeklärtem Writer oder Lock warten und alarmieren. Keine automatische Entfernung einer S3-Sperre. |
| `published` oder `aborted` | Erfolg nur nach bestätigtem Readback. Abbruch erst nach geklärtem Ausgang und lokalem Abbau. Nur bei sicher fehlendem Manifest neu aufnehmen. Wartung getrennt wiederholen. |

Die Dienstphase verweist auf den Runner-Beleg, sie ersetzt ihn nicht. Bei Dienst- oder Runner-Start vor neuen Aufträgen Belege und tatsächliche LVs abgleichen. Auch nach einem SQLite-Rollback oder beim Rejoin des alten Besitzers nur eigene Reste bereinigen, niemals alte Uploads wieder starten. Zweimalige Recovery muss dieselbe Entscheidung liefern.

Geplante Änderungen wie `switch`, Rejoin, `disable`, `purge`, Diskänderungen und zweite Aufnahme gegen den Auftrag serialisieren. Eine angeforderte Abschaltung soll einen langsamen Upload abbrechen können, ohne selbst die gehaltene Instanzsperre zum Abbruchsignal zu benötigen. Gastende oder Verlust der Bindung verbietet eine neue Veröffentlichung. **Notübernahme nach bestätigtem Fencing hat Vorrang** und benötigt weder den alten Runner noch den Store. Bei einer bereits abgeschickten Veröffentlichung muss der neue Besitzer vor der nächsten Sicherung den Slot abgleichen. Backup-Recovery erteilt kein Startrecht und hebt keine Quorumsperre auf.

Im [Scheduler](../../internal/service/backup_schedule.go) und [Monitoring](../../internal/service/ha_backup_monitor.go) die pauschale Wartungsfenster-Meldung durch den konkreten Grund ersetzen. Die rein lesende Besitzerprüfung auch für fällige Restore-Tests und Retention verwenden, ohne den Gast einzufrieren. Vor jeder Löschung Besitzer und Policy erneut bestätigen. Bei fehlgeschlagenem Restore-Test keine Retention. Bestehende Status- und Auditwege um Phase, Dauer, Blockierungsgrund, knappste Reserve, ausstehenden Abbau und Alter der letzten geprüften Sicherung ergänzen. Keine Tokens oder Gastbefehle in Metriken.

##### 6.3e.4.6: Abnahme und schrittweise Einführung

1. **Modell und Regressionen.** Hegel und Mutationen für doppelte Anfragen, alte Boots, fehlende Abschlussbelege, verlorene Antworten und Recovery vor und nach jedem Übergang. Go- und Race-Tests für konkurrierende Besitzerwechsel, Abbruch bei blockiertem Stream und Store-Sperrfolge. Gestoppte HA-Backups, bestehende Freeze-Hooks und normale LVM-VMs unverändert testen.
2. **Echter HA-Cluster.** [6.3e.3](../../test/qemu/ha_cluster.py) mit laufendem Primary ergänzen. Directory, gedrosseltes SSH und S3, manuell und per Policy, vor und nach Switch und Notübernahme. Upload blockieren und weitere Gastbestätigungen nachweisen. Ausfall während Anlage, Upload, Abbau und Manifest-Readback, voller Thin-Pool, Thick-Überlauf, Witness-Ausfall, Partition und Live-Rejoin. Kein Teilsatz, keine verlorene bestätigte Transaktion, höchstens ein Manifest pro Slot. Auf unabhängigem Host ohne Zugriff auf die Originale alle Disks vergleichen und booten. Abschlussmarker muss vorhanden sein, Folgemarker fehlen.
3. **Last im Labor.** 100 GiB logisch mit 5 und 80 GiB reproduzierbarer Belegung auf Thin und Thick, geringe und gesättigte Last, zufällige 4-KiB-Writes und Überschreibungen. Pro Kombination 100 Aufnahme-/Abbauzyklen und ein vollständiger Live-Restore. Pro Backend und Belegung genügt ein gestoppter Vergleich, da der Gast dann nicht mehr schreibt. Insgesamt 800 Zyklen und zwölf Restores. Der optionale Langzeittest `--snapshot-endurance` behält fünf Live-Restores und einen gestoppten Vergleich pro Kombination bei. Gegen dieselbe VM ohne Backup und den gestoppten Direktstream messen: ACK-Verteilung einschließlich Ausreißern, Gast-`fsync` p95/p99, DRBD-Latenz, Durchsatz, CPU, Reserve und Haltezeit. Kleine Fälle in CI, große erst nach Platzprüfung. Eine Sekunde bleibt Richtwert. Datenverlust, falsche Veröffentlichung, unkontrolliertes Einfrieren oder unsicherer Abbau sperren die Freigabe.
4. **Rollout.** Zwei unabhängige Reviews zu Geräte-/Gastkonsistenz und Recovery/Store. [Betriebshandbuch](../tasks/drbd-ha.md), [Backup-Anleitung](../tasks/offsite-backups.md) und Alarmregeln vor Freigabe aktualisieren. Beide Datenhosts und Gast-Helfer zuerst aktualisieren. Eine Test-VM manuell sichern, isoliert wiederherstellen, Besitzer wechseln und wiederholen. Erst dann die gebundene Policy auf beiden Hosts kontrolliert aktivieren. Bei geändertem Policy-Hash keine bestehende HA-Bindung still umdeuten. Für den Rückweg neue Live-Aufträge sperren, laufende Aufträge und unklare Manifeste klären, Rest-LVs prüfen und den gestoppten Direktstream nachweisen. Kein Umbau laufender VMs und kein Downgrade mit offenen Belegen.

###### Abnahmestand im QEMU-Labor

Der Importhost hatte beim Restore keinen Zugriff auf die beiden Datenhosts oder den Witness. Die Zeit beginnt nach `backup restore-test` und endet mit der SQL-Prüfung im gestarteten Gast. Jeder Wert ist ein Einzellauf, keine garantierte Wiederanlaufzeit.

| Store | Gestoppte Sicherung | Live, manuell | Live, per Policy nach Rejoin |
| --- | ---: | ---: | ---: |
| Directory | 11,204 s | 12,730 s | 11,915 s |
| SSH | 11,229 s | 12,056 s | 12,148 s |
| S3 | 8,898 s | 12,205 s | 11,922 s |

Der Policy-Test wechselt den Besitzer von A nach B und schaltet B nach dem zweiten Backup hart aus. A übernimmt, verschiebt aber die nächste Live-Sicherung, bis B wieder synchron ist. Der Importhost prüft die ersten beiden Sicherungen mit `restore-test`. Beim dritten Backup vergleicht er vor dem Boot alle drei Disks mit den Prüfsummen der Quell-Snapshots.

Beim blockierten SSH-Upload dauerte der Stop 3,087 s. Nach getrenntem Witness, unterbrochenem Datenlink oder erschöpfter Thin-Schreibreserve entfernte der Runner den Satz, während der Upload noch blockiert war. Der SSH-Test füllte außerdem den Thin-Pool und provozierte einen Thick-COW-Überlauf. Beim ungültigen Thick-Snapshot blieb die Sperre bis zum manuellen Eingriff bestehen. Der Test prüft in jedem Fehlerfall neue Schreibbestätigungen für Root- und Datenbankdisk und den unveränderten Manifestbestand.

Die [Lastmatrix](../reference/testing.md) ist ein separates Freigabekriterium. Die vier Reihen mit 80 GiB Belegung stehen für einen eigenen Testhost aus. Der erste Lauf in der verschachtelten QEMU-Umgebung wurde vor Abschluss des Restores abgebrochen und zählt nicht zur Abnahme. Die folgenden 5-GiB-Messungen stammen aus dem früheren Testlauf. Seine Restorezeiten enthalten noch das Löschen der Store-Objekte und der Testdisks. Der überarbeitete Test misst beides separat und prüft zusätzlich die Nutzdaten gegen die bestätigten Schreibvorgänge.

Für Thin mit 5 GiB Belegung und 100 ms Schreibpause lagen beim Wechsel zur kürzeren Matrix bereits zwei vollständige Live-Restores vor. Bei beiden stimmten die drei Disk-Prüfsummen sowie Transaktion und Token mit dem jeweiligen Schnitt überein. Die externe Folge von 14.001 Schreibbestätigungen war lückenlos. Beide Messungen decken **eine** Kombination ab. Die 100 kurzen Aufnahmezyklen laufen dafür in einer separaten Messreihe.

| Schnitt | Freeze bis Thaw | Sicherung | Logischer Durchsatz | Restore mit Prüfung und Boot |
| --- | ---: | ---: | ---: | ---: |
| 30 | 550 ms | 778,86 s | 131,47 MiB/s | 968,66 s |
| 6.901 | 537 ms | 832,14 s | 123,05 MiB/s | 991,80 s |

**Schreiblatenz bei 5 GiB Belegung.** Alle vier Reihen mit je 100 Schnitten sind abgeschlossen. Der Pilot führt den Restore auf demselben QEMU-Datenhost aus, während der ursprüngliche Gast weiterschreibt. Bei Thin mit 100 ms Schreibpause liefen die Restores separat (siehe oben).

| Backend | Schreibpause | Längste ACK-Lücke am Schnitt | Längste ACK-Lücke der Reihe | Lücken ≥ 1 s im Restore-Fenster / insgesamt |
| --- | ---: | ---: | ---: | ---: |
| Thin | 100 ms | 0,97 s | 0,97 s | separat / 0 |
| Thin | 0 ms | 1,06 s | 12,06 s | 84 / 88 |
| Thick | 100 ms | 0,97 s | 16,73 s | 74 / 75 |
| Thick | 0 ms | 1,11 s | 10,04 s | 78 / 79 |

236 der 242 Lücken ab einer Sekunde lagen zwischen dem ersten Snapshot-Abbau und dem nächsten Freeze. In diesem Zeitfenster liefen Restore, Prüfsummenvergleich und Kontrollboot. Auch im Gast selbst dauerte die längste Transaktion bis zu 16,72 s. Ob gemeinsam genutzte I/O-Ressourcen die Ausreißer verursachen, bleibt offen. Diese Messung belegt keine entsprechende Pause beim Restore auf einem anderen Host.

<details>
<summary>Zurückgestellt: zusätzlicher Mapper oberhalb von DRBD (kein Teil der Umsetzung)</summary>

Pro Disk ein stabiles Device-Mapper-Gerät vom Typ `snapshot-origin` zwischen Firecracker und dem jeweiligen DRBD-Minor. Den Gast bereits damit booten. Ein lokales, getrenntes Copy-on-Write-Gerät (COW) pro Disk nimmt bei der ersten Überschreibung den alten Block auf. Den Snapshot nur lesbar öffnen. Unveränderte Blöcke liest er weiter über DRBD. Deshalb ist er bis zum vollständigen Upload vom Besitzer abhängig und kein eigenständiges Backup.

| Annahme | Vor dem ersten Gastversuch nachweisen |
| --- | --- |
| Alle Schreibwege laufen über den Origin. | Zuerst mit Wegwerfgeräten und DRBD 9.2.21 prüfen, ob Origin und Snapshot denselben Minor öffnen können und anschließend wieder alle Referenzen freigeben. Geräteidentität, Größen, Tabellen, Holder, Flush/FUA, Discard und Fehlerweitergabe prüfen. Direkte Schreiböffnungen auf dem Minor ausschließen. Kein Snapshot des Backing-LV, kein `thin_delta` unter aktivem DRBD. |
| Der Gast sieht immer dasselbe Gerät. | Den Origin vor dem Start anlegen und bis zum Gastende behalten. Keine Umschaltung offener Firecracker-FDs. Die [Live-Prüfung](../../internal/vmrunner/ha_live_devices.go) verlangt heute direkt den DRBD-Major und die Disksequenz. Im Pilot die vollständige Kette aus Gast-FD, Jail-Gerät, DM-UUID, Tabelle, Minor, Disksequenz und HA-Beleg prüfen. Kein pauschales Zulassen von DM-Geräten. |
| Eine Pause allein genügt nicht als I/O-Beleg. | Im [gepinnten Firecracker](https://github.com/firecracker-microvm/firecracker/blob/f98cb75005a5c04a8a17c6a92b85a6727bbdebd2/src/vmm/src/lib.rs#L535-L545) parkt `pause_vm` die vCPUs. [prepare_save](https://github.com/firecracker-microvm/firecracker/blob/f98cb75005a5c04a8a17c6a92b85a6727bbdebd2/src/vmm/src/devices/virtio/block/virtio/device.rs#L815-L827) behandelt Drain und Flush separat. srv nutzt [Async und Writeback](../../internal/vmrunner/vmrunner.go). Weder `PATCH /vm` noch ein leeres DRBD-I/O-Zählerbild beweist, dass alle vorgelagerten Writes abgeschlossen sind. |
| Der Abbau ist genauso sicher wie die Erstellung. | Laut [Kernel-Dokumentation](https://docs.kernel.org/admin-guide/device-mapper/snapshot.html) muss der zugehörige Origin beim Laden **und Entladen** des Snapshot-Targets suspendiert sein. Exakte Reihenfolge mit dem Testkernel prüfen, inklusive Teilfehler, invalidem Snapshot und offenen Lesern. Niemals `snapshot-merge`, kein erzwungenes Entfernen eines aktiven Origin. |

Zuerst eine Disk, dann Root, angeschlossenes Datenvolume und abgehängtes Archiv innerhalb einer DRBD-Ressource. Beide Datenhosts und den Witness verwenden. Auf Thin und Thick den normalen Betrieb einmal ohne Mapper und einmal mit inaktivem `snapshot-origin` messen. Bevor ein Gast startet, müssen nach vollständigem Abbau Demotion, erneute Promotion und direkter Zugriff im gestoppten Zustand funktionieren. Wenn Claims, Flush-Semantik oder Rückbau nicht belegbar sind, diesen Ansatz stoppen. Keine bestehende Schutzprüfung abschalten.

###### Mapper-Versuch: Gemeinsamen Schnitt unter Firecracker herstellen

Der erste Gast kooperiert über einen vorab verbundenen Testkanal. Die [Freeze-/Thaw-Logik](../../internal/provision/offsite.go) liefert das Muster für Bestätigung und Watchdog. Der heutige HA-Pfad erlaubt keinen Freeze-Hook. Den Test ausschließlich im Harness aufbauen. Ohne kontrollierte Schreiber gibt es keine Zusage für beliebige Gäste, direkte RAW-Schreiber oder anwendungskonsistente Datenbank-Backups.

1. **Vorbereiten, ohne Writes anzuhalten.** Gesunder Primary, aktuelles Boot- und Startrecht, beide Datenkopien synchron, Quorum, keine laufende HA-Änderung. Layout und alle Geräte einschließlich abgehängter Disks prüfen. Lokale COW-LVs und leere DM-Geräte vorab reservieren, aber noch keine Snapshot-Targets laden. Zunächst nichtpersistente Snapshots (`N`), genau ein Satz pro VM. Beleg mit Auftrags-ID, Boot, Ressource, Generation und Geräteidentitäten vor der ersten Sperre schreiben. Unabhängigen Host-Wächter vorab scharf schalten.
2. **Schreiber anhalten.** Der Gast schließt laufende Transaktionen ab, blockiert neue Writes und meldet die letzte bestätigte Sequenz. Dateisysteme einschließlich Root synchronisieren und einfrieren, jedes betroffene Gerät flushen und alle Bestätigungen derselben Auftrags-ID zuordnen. Für RAW im zweiten Versuch den einzigen Schreiber explizit anhalten, seine ausstehenden direkten I/Os abschließen und `fsync` bestätigen. `fsfreeze` allein deckt RAW nicht ab. Der Gastagent muss ohne Schreibzugriff auf eingefrorene Dateisysteme antworten und auftauen können.
3. **Alle Origins sperren.** Unter unveränderter Bindung regulär mit Drain suspendieren, keine `noflush`-Abkürzung. Prüfen, dass keine Dirty Pages oder nachlaufenden Async-Writes die Grenze überqueren. Kein zusätzliches `drbdadm suspend-io` unter einer noch zu leerenden Queue. Erst wenn **alle** Origins ruhen, die Snapshot-Targets laden und aktivieren. Keine einzelne Disk früher freigeben. Größen, COW-Zuordnung, Leseschutz und Status des gesamten Satzes prüfen.
4. **Gast freigeben.** Alle Origins wieder aktivieren, dann Dateisysteme in umgekehrter Reihenfolge auftauen und die Schreiber freigeben. Bestätigte Freigabe und erste neue externe Transaktion abwarten. Bei verlorenem Freeze- oder Thaw-Beleg, vorzeitigem Watchdog oder Teilaufnahme den ganzen Satz verwerfen. Weder Netzwerkzugriff zum Store noch Vollscan, Kompression oder RAM-Snapshot gehören in die Schreibpause.
5. **Unter Last lesen.** Den Upload zunächst absichtlich blockieren. Der Gast muss weiter schreiben, auch auf bereits gesicherten und noch ungelesenen Bereichen. Ausschließlich aus den Snapshot-Geräten lesen. Im Pilot einen unabhängigen vollständigen Vergleich und anschließend den vorhandenen [Offsite-Writer](../../internal/offsite/store.go) mit der Diskreihenfolge aus [haCapture](../../internal/provision/ha_offsite.go) erproben. Niemals auf das aktuelle Origin zurückfallen. Den Aufnahmezeitpunkt statt des späteren Uploadbeginns verwenden.
6. **Abbauen und veröffentlichen.** Leser schließen, gültigen Endstatus jedes Snapshots und vollständigen Stream prüfen. Origins zum Entladen erneut kontrolliert sperren und wieder freigeben. Abbau unter Schreiblast separat messen. Eine unvollständige Aufnahme darf den Writer nicht bis zum Manifest führen. Vor Veröffentlichung Eigentümer, Generation, Slot, Policy und Store-ID unter der Store-Sperre erneut prüfen. Unklare Antworten wie in 6.3e.3 durch Abgleich des Slots klären, keine doppelte Veröffentlichung.

###### Mapper-Versuch: Fehler dürfen die VM nicht eingefroren lassen

Der Host-Wächter läuft unabhängig von CLI, srv und dem Aufnahmeprozess. Er kennt die exakten Geräte, den Zustand vor dem Versuch und die Frist auf einer monotonen Uhr. Vor jedem Eingriff Absicht protokollieren und anschließend den Kernelzustand lesen. Der Gast hat zusätzlich einen eigenen Thaw-Wächter. Beide müssen bei verlorenen Antworten funktionieren. Im Pilot zunächst nach 700 ms den normalen Aufnahmeversuch abbrechen und 300 ms für den Rückweg anstreben. Das ist ein Messbudget, keine Garantie gegen blockierte Kernel-I/O.

| Unterbrechung | Sichere Reaktion und Nachweis |
| --- | --- |
| Vor oder während Freeze, Timeout auf Disk 2 von 3, verlorene Antwort | Keine Publikation. Tatsächlich suspendierte eigene Origins ermitteln, teilweise geladene Targets nur unter korrekter Sperre entfernen. Origins zuerst aktivieren, Gast danach auftauen. Bei unklarem DM-Zustand Gast-I/O priorisieren, gültig geladene Targets bis zum sicheren Abbau belassen. |
| Dienst oder Aufnahmeprozess stirbt, während Origins suspendiert sind | Wächter muss den ursprünglichen Gast ohne Neustart wieder schreibfähig machen. Nach Neustart Beleg und DM-Tabellen zweimal abgleichen. Keine fremde Sperre lösen. Bei nicht belegbarer Zuordnung Alarm und keine automatische Freigabe des Verfahrens. |
| COW fast voll, voll, Lesefehler oder langsamer Store | Daten- und Metadatenreserve überwachen. Vor Erschöpfung abbrechen. Überlauf separat erzwingen: kein Manifest, keine verlorenen Gast-Writes. Auch die Folgen eines langsamen oder ausgefallenen COW-Geräts auf produktionsähnliche Schreiblast messen. |
| Resync, Quorumverlust, Partition, Gastende, Host-Reboot oder Takeover | Bei Resync nicht beginnen. Bei Verlust der belegten Zuständigkeit keine weitere Veröffentlichung zulassen. Keine Quorum- oder Fencing-Regel übergehen. Nach Reboot lokale `N`-Snapshots nie wiederverwenden. Der neue Besitzer muss ohne lokale COW-Daten des alten Hosts übernehmen können. |
| `switch`, Rejoin, `disable`, `purge`, zweites Backup oder Layoutänderung | Gegen den gesamten Auftrag bis zum bestätigten Abbau und geklärten Veröffentlichungsstatus serialisieren. Gestoppte Recovery, Live-Rejoin und reguläre Übergabe nach dem Versuch erneut durchführen. Keine Änderung der HA-Generation durch das Backup. |

Jede Grenze vor und nach der Aktion mit Prozessabbruch testen. Bei einem Storage-Ausfall, der bereits ohne Backup I/O blockiert, die Ausfallzeit getrennt dokumentieren. Der Wächter darf keine DRBD-Sperre aufheben, um das Zeitziel zu erreichen. Jeder nicht auflösbare Hänger oder Verlust bestätigter Writes sperrt die Integration.

###### Mapper-Versuch: Unterbrechung und Konsistenz unabhängig messen

- Der externe Treiber schickt fortlaufend nummerierte Schreibaufträge mit höchstens 10 ms Abstand im Leerlauf. Er erfasst Sendezeit, Antwort und Sequenz mit derselben monotonen Uhr. Erst nach dauerhaftem Commit bestätigen. Für jeden Schnitt die größte ACK-Lücke bei Erstellung, während des Lesens und beim Abbau sowie die Summe der beiden Eingriffszeiten berichten. Keine Baseline abziehen. Auch den normalen Betrieb ohne Backup und mit inaktivem Mapper messen.
- SQLite mit `synchronous=FULL` und ein zweites dauerhaftes Journal auf einer anderen Disk verwenden. Vor dem Freeze einen gemeinsamen Abschlussmarker bestätigen, unmittelbar danach einen unterscheidbaren Folgemarker schreiben. Abgehängtes Volume bereits vor HA markieren. Auf dem isolierten Restore-Host alle Diskgrößen und Prüfsummen vor dem Boot, danach `integrity_check`, Reihenfolge und beide Journale prüfen. Der Abschlussmarker muss vorhanden sein, der Folgemarker darf nicht enthalten sein. Keine Reparatur aus dem externen Testprotokoll.
- Kleine Fixture aus 6.3e.3 zuerst, danach 100 GiB logisch (16/64/20 GiB), niedrige und hohe Belegung, Thin und Thick, geringe und gesättigte Schreiblast, wiederholte Überschreibungen und zufällige 4-KiB-Writes. Pro Kernkombination mindestens 100 kurze Aufnahme-/Abbauzyklen und fünf vollständige Sicherungen mit isoliertem Restore. Directory, gedrosseltes SSH und S3 über die bestehende Matrix abdecken. Große Läufe erst nach Platzprüfung im Labor.
- Median, p95, p99 und Maximum der ACK-Lücken in der Zyklusreihe, `fsync`-Latenzen, Durchsatz, COW-Spitze, CPU und Dauer bis zur externen Sicherung protokollieren. Fehlversuche und abgebrochene Aufnahmen mitzählen. Den zusätzlichen Schreibaufwand des permanenten Mappers vom Aufwand während eines aktiven Snapshots trennen.

###### Mapper-Versuch: Entscheidung vor jeder produktiven Integration

**Vollständige Konsistenz ist Pflicht.** Die Unterbrechung anhand von Verteilung, Häufigkeit und Dauer der Ausreißer einschließlich Abbau beurteilen. Kontrollierte Abbrüche getrennt ausweisen. Wenn nur kooperierende Gäste bestehen, gilt das Ergebnis ausschließlich für diese Gäste. Für RAW oder Gäste ohne Agent braucht es einen eigenen Nachweis. Dauerhafte Mehrkosten, Platzbedarf und Grenzwerte für den Pilotbetrieb mit dem Betreiber bewerten.

Erst danach über eine Änderung des produktiven Gerätepfads entscheiden. Sie betrifft Startbelege, Jail, Gerätesperren, Live-Rejoin, Demotion, Recovery und bestehende Direkt-Backups mit `O_EXCL`. Vor Integration gemeinsame Zustandsübergänge modellieren, zweimalige Recovery und gezielte Mutationen prüfen, 6.3e.3 und die HA-Ausfallmatrix erneut ausführen. Zwei unabhängige Reviews: Kernel-/I/O-Konsistenz und Fehlerbehandlung/Messmethodik. Kein Live-Umbau bestehender Gäste. Rückweg im Labor: Upload abbrechen, Leser schließen, geordnet abbauen, Gast kontrolliert stoppen, Mapper entfernen, exklusive DRBD-Prüfung und bisherigen Startpfad nachweisen. Nie COW-Daten in Produktionsgeräte zurückspielen.

</details>

##### Referenz A: Sperrzeiten des gestoppten Direktstreams

Den bestehenden [HA-Cluster](../../test/qemu/ha_cluster.py) um einen separat aufrufbaren Messlauf ergänzen. Der Betreiber stoppt und startet weiterhin selbst. Im Versuch übernimmt das der externe Treiber über dieselben SSH-Befehle. Keine automatische Abschaltung durch eine Policy. Manuelles `backup create` und fälligen Policy-Slot getrennt messen.

| Abschnitt | Heutiger Code und Messpunkt |
| --- | --- |
| Anwendungsstopp | Letzte extern bestätigte SQLite-Transaktion, Stop-Anforderung, bestätigter Stillstand und Beginn des Backup-Jobs erfassen. Die Wartezeit auf den Scheduler separat ausweisen. |
| Vorbereitung | [runOffsite](../../internal/service/offsite.go) sperrt die Instanz. [CreateSeries](../../internal/offsite/store.go) nimmt die Store-Sperre, prüft Identität und Slot und führt ggf. `dump_command` vor der Disk-Aufnahme aus. Diese Zeit fehlt in reinen Disk-Benchmarks. |
| Datenstrom | [BackupHA](../../internal/vmrunner/ha_backup.go) öffnet alle DRBD-Minors exklusiv, prüft den Besitzer und liest Root sowie alle Volumes. [haCapture.capture](../../internal/provision/ha_offsite.go) reicht die Bytes synchron an den Writer. Ein langsames Ziel bremst damit auch den Runner. Erste und letzte Bytes, Wartezeit beim Schreiben und gültigen Abschlussbeleg erfassen. |
| Veröffentlichung | Ende der Indexerstellung, Präsenzprüfung, Manifest-Readback und Freigabe der Store-Sperre getrennt protokollieren. Ein bestätigtes Manifest ist noch kein bestandener Restore-Test. |
| Wartung und Start | [backupTick](../../internal/service/backup_schedule.go) versucht nach dem Job erneut die Instanz zu sperren. Fälligen Restore-Test und Retention bis zum Ende von `maintainScheduled` messen. Startversuche, erste Startfreigabe und erste neue extern bestätigte Transaktion erfassen. Ein Jobende garantiert keine sofortige Startfreigabe. |

Für die Unterbrechung zählt die Lücke zwischen den beiden Anwendungsbestätigungen auf derselben monotonen Uhr des Treibers. Zusätzlich die reguläre Bestätigungslücke ohne Backup und die reine Stop-/Startzeit messen. Überlappende Lese- und Uploadzeiten nicht addieren. Scheduler-Zeitsprünge nur außerhalb der Messung. Bei einem wiederholten Slot muss der Store dieselbe ID liefern, ohne erneuten Vollscan. Diesen Fall getrennt ausweisen.

##### Zurückgestellte Alternative B: Lokaler Zwischenstand

Die folgenden Notizen gelten nur bei einer späteren Entscheidung für längere Wartungsfenster. Sie sind kein Arbeitspaket der Live-Machbarkeit.

Nur im Testaufbau und zunächst für planmäßige, an eine Store-ID gebundene Disk-Sicherungen ohne Dump oder Freeze. Manuelle Aufträge, Hooks, ungebundene VMs und ältere Runner behalten den bisherigen Pfad. Kein neues Archivformat, kein zweiter Chunk-Writer und keine Abhängigkeit von `srv-front`.

1. **Vor dem Stopp prüfen.** Owner, Boot-Beleg, Generation, Diskliste, Policy, Store-ID und vorhandenen Slot prüfen. Die Vorprüfung reserviert kein Schreibrecht. Auf einem dedizierten, geschützten lokalen Dateisystem Platz für die Summe der logischen Größen plus Metadaten und Betriebsreserve tatsächlich vorallozieren. Bei 100 GiB logisch mindestens 100 GiB Nutzdatenplatz, auch bei fast leerem Thin-Volume. Keine Überbuchung des DRBD-Pools. Bei Platzmangel vor dem Stopp ablehnen, kein stiller Wechsel auf den langsameren Direktstream.
2. **Stillstand bestätigen.** Unter Instanzsperre die Bindung erneut prüfen und den Auftrag dauerhaft reservieren. An Instanz-UUID, Backup-Serie, Ressource, Generation, Owner-Boot, Konfigurationshash, Store-ID, Policy-Hash und Slot binden. Die bestehende HA-Operation und ihre Startquittung bleiben unverändert. Der Standby darf weder aufnehmen noch veröffentlichen.
3. **Einmal lesen.** `BackupHA` unverändert verwenden. Die geordnete Diskliste mit ID, Größe und Anschlussstatus aus derselben Bindung übernehmen. In einem privaten Verzeichnis (0700, Dateien 0600, keine Symlinks) pro Disk exakt die erwartete Länge schreiben und dabei SHA-256 berechnen. Vorhandene Transferlimits für DRBD-Lesen, lokale Ein-/Ausgabe und Netz getrennt anwenden. Keine komplette Disk im RAM puffern.
4. **Satz abschließen.** Erst nach gültigem Nonce-Echo, erfolgreichem Schließen aller Geräte und vollständiger Größenprüfung die Dateien synchronisieren, Schreibhandles schließen, Metadaten und Hashes dauerhaft schreiben und das Verzeichnis atomar umbenennen. Elternverzeichnis synchronisieren, erst dann den fertigen Zustand vermerken. Unter der Annahme „nur srv kontrolliert die Disks“ ausschließlich lesende Handles für den Upload öffnen. Beim Lesen Länge und Hash pro Disk nochmals prüfen. Ein Fehler verhindert das Manifest.
5. **Start und Upload trennen.** Erst jetzt darf der Betreiber denselben Gast auf demselben Besitzer wieder starten. Der Upload liest nur den abgeschlossenen Satz. Der Gast muss während eines absichtlich blockierten Uploads neue Transaktionen bestätigen können. Vor und nach dem Start dürfen sich die gesicherten Daten nicht ändern.
6. **Bestehenden Store verwenden.** `CreateSeries` mit demselben Slot, ursprünglichem Aufnahmezeitpunkt und den eingefrorenen VM-Metadaten aufrufen. Die verbindliche Slot-Prüfung unter Store-Sperre bleibt erhalten. Den bestehenden Vollindex, Parts-Fallback, Verschlüsselung und Manifest-Readback nutzen. Das heutige `CreatedAt` entsteht erst in `CreateSeries`: für den Zwischenstand den tatsächlichen Aufnahmezeitpunkt einsetzen, damit ein später Upload die Sicherung nicht jünger erscheinen lässt. Kein Store-Lock während des lokalen Vollscans.

**Startrecht, Übergabe und Wiederanlauf bei B**

Die Instanzsperre einfach früher zu lösen wäre unsicher. Der [heutige Owner-Probe](../../internal/provision/ha_offsite.go) setzt einen gestoppten Gast voraus. Für die Veröffentlichung bei laufendem Gast braucht der Runner eine getrennte, rein lesende Prüfung der aktuellen Bindung. Sie darf weder Geräte erneut exklusiv öffnen noch ein Startrecht erteilen. Die vorhandenen Prüfungen für den [Live-Rejoin](../../internal/vmrunner/ha_rejoin.go) auf Boot, Startquittung, Prozess und Gerätebelegung wiederverwenden. Bei gestopptem Gast den bisherigen Probe nutzen. Einen Übergang zwischen beiden Zuständen abwarten und neu prüfen.

| Dauerhafter Zustand | Erlaubt | Bei Fehler oder Neustart |
| --- | --- | --- |
| `capturing` | Nur Aufnahme. Start und konkurrierende Änderungen bleiben gesperrt. | Runner-Ende feststellen, unvollständige Dateien verwerfen. Kein Upload aufgrund eines Dateinamens allein. |
| `sealed` | Normaler Start und Stopp desselben Besitzers, lesender Zugriff auf den Satz. | Beleg, Dateien und Bindung neu prüfen. Bei neuem Host-Boot keine automatische Wiederverwendung. |
| `uploading` | Gastbetrieb und ein Uploader pro Auftrag. | Zuerst unter Store-Sperre nach Serie, Slot und Policy suchen. Eine vorhandene vollständige Generation übernehmen, sonst nur aus einem gültigen Satz erneut hochladen. |
| `uncertain` | Gastbetrieb nur mit unabhängig gültigem Startrecht. Keine neue Veröffentlichung oder Löschung. | Bei verlorener Antwort, abweichender Identität oder unklarer Sperre den Ausgang klären. Eine S3-Sperre nie automatisch entfernen. |
| `published` | Externe ID und Zeitpunkt sind bestätigt. Lokale Kopie aufräumen, fällige Wartung getrennt verfolgen. | Aufräumen idempotent fortsetzen. Bei fehlgeschlagenem Restore-Test keine Retention und keine zweite Aufnahme desselben Slots. |

Die lokale Reservierung muss vor jeder konkurrierenden Änderung im Service und im Runner sichtbar sein, auch nach Dienstneustart oder Rückspielen einer alten SQLite-Datenbank. Den dauerhaften Runner-Beleg mit dem Dienstzustand abgleichen. Bei Widersprüchen keine neue Aufnahme oder Übergabe zulassen. Die Reservierung ersetzt niemals das DRBD-Quorum oder die unabhängige Abschaltbestätigung. Eine Notübernahme nach bestätigtem Ausfall darf nicht von einer Datei auf dem abgeschalteten Host abhängen. Der zurückkehrende Host darf einen alten Auftrag nicht mehr veröffentlichen.

Während Aufnahme und Upload `switch`, Rejoin, `disable`, `purge`, Layoutänderungen und weitere Aufnahmen derselben VM abweisen. Erst nach bestätigter Veröffentlichung oder nachweislich beendetem Abbruch freigeben. Vor `publish` unter bestehender Store-Sperre Auftrag, aktuelle Zuständigkeit, Policy und Satz erneut prüfen. Dafür im Store unmittelbar vor dem Manifest-Schreiben eine Prüfung vorsehen, nicht erst nach Rückkehr aus `CreateSeries`. Keine blockierende Instanzsperre unter Store-Sperre anfordern: bei Konkurrenz abbrechen und erneut prüfen. Ein bereits unterwegs befindliches Manifest kann trotz Abbruch eintreffen. In diesem Fall gilt `uncertain`.

Der Scheduler muss laufende Aufträge auch bei gestarteter VM weiterverfolgen, darf daraus aber keine neue Live-Aufnahme ableiten. Restore-Test und Retention brauchen einen eigenen, wiederholbaren Wartungsschritt. Den Eigentümer vor Wartungsbeginn und vor jeder Löschung erneut prüfen, Übergaben während der Wartung ausschließen. Solange diese Prüfung für laufende Gäste fehlt, Wartung sichtbar als ausstehend melden und bis zum nächsten bestätigten Stillstand verschieben. Keine Freigabe, wenn dadurch das vereinbarte Prüfintervall verletzt wird.

**Vergleich und Ausfalltests bei B**

**Messmatrix:** 100 GiB logisch je VM (16 GiB Root, 64 GiB angeschlossen, 20 GiB abgehängt), HA-Replikate auf Thin und Thick. Pro Variante 5 und 80 GiB reproduzierbare Nutzdaten mit identischer Verteilung und Prüfsummen, nicht nur Nullen. Belegung und Kompression separat erfassen. Direktstream und Zwischenstand gegen lokales Directory und auf 50 MiB/s begrenztes SSH testen. Jeweils leere Serie und Folge-Slot mit 64 MiB verteilten Änderungen vergleichen. Pro Kombination mindestens fünf Läufe, identische Schreiblast und derselbe Startzustand. S3 zusätzlich für die Fehlerfälle und einen Vergleich mit demselben Netzlimit verwenden. Kleine Fixtures in der CI behalten, große Läufe nur nach Kapazitätsprüfung im Labor.

Pro Lauf Host-, Kernel-, DRBD- und Pooldaten, Limit, Beginn und Ende aller Abschnitte, logische und physische I/O-Bytes, Netzbytes, temporären Spitzenbedarf, Gast-`fsync`-Latenz (p95/p99), Alter des letzten externen Stands und Zeitpunkt des bestandenen Restore-Tests protokollieren. Median, schlechtesten Lauf, Abbrüche und Wiederholungen ausweisen. Beispiel für die Untergrenze: 100 GiB bei 500 MiB/s brauchen allein zum Lesen 204,8 Sekunden. Ein lokaler Zwischenstand spart davon nichts und verursacht zusätzliche Schreib- und Lesezugriffe. Bei hoher Deduplizierung kann der Direktstream schneller sein.

| Prüfung | Erwartung |
| --- | --- |
| Kein Platz, Quota, I/O-Fehler, gekürzte Disk, falscher Abschlussbeleg, fehlgeschlagenes `fsync` | Keine Freigabe aufgrund eines unvollständigen Satzes. Nach bestätigtem Abbruch ist der gewöhnliche Startpfad wieder nutzbar. |
| Prozessabbruch vor und nach jedem Zustandswechsel, Host-Reboot, alte SQLite-Kopie, beschädigter lokaler Satz | Recovery zweimal ausführen. Gleiche Entscheidung, kein unberechtigter Upload, keine verwaiste Reservierung nach eindeutigem Abschluss. |
| Start während Aufnahme, Start während Upload, laufende Schreiblast, konkurrierende Übergabe und Rejoin | Start erst ab `sealed`. Gast schreibt während des Uploads weiter. Restore enthält exakt die extern bestätigten Transaktionen bis zum Aufnahmepunkt, keine späteren. |
| Owner-Verlust, Witness-/Datenlinkverlust, Generationenwechsel, geänderte Policy oder Store-ID | Ohne gültigen Beleg kein neuer Manifest-Schreibversuch. Nach Fencing prüft der neue Besitzer den Slot, bevor er eine neue Sicherung anlegt. |
| SSH-Abbruch, S3-Lock, verlorene Manifestantwort, abgelaufener Slot, fälliger Restore-Test | Kein doppelter Slot und keine neue Zeitangabe für alte Daten. Alte gültige Sicherung bleibt nutzbar. Kein Löschen bei unklarer Veröffentlichung oder fehlgeschlagener Prüfung. |

Die [Service-Tests](../../internal/service/backup_ha_test.go) und Runner-Tests um die Freigabegrenzen ergänzen. Die Zustandsfolge mit zweimaliger Recovery modellieren und durch Mutationen prüfen, die Abschlussbeleg, Besitzerprüfung oder Übergabesperre auslassen. Die Restore-Matrix aus 6.3e.3 für beide Wege wiederverwenden, einschließlich vollständigem Diskvergleich auf einem frischen Host. Zum Abschluss Go, Vet, Race und zwei unabhängige Reviews zu Konsistenz und Messmethodik.

**Rückweg bei B:** Neue Zwischenstände sperren. Laufende Aufträge abschließen oder kontrolliert abbrechen, unklare Veröffentlichungen im richtigen Store klären. Erst danach lokale Dateien und Reservierungen entfernen. Den nächsten fälligen Slot mit dem gestoppten Direktstream sichern und isoliert wiederherstellen. Kein Downgrade mit offenen Aufträgen und keine automatische Löschung der letzten verifizierten Sicherung.

#### 6.3e.5: Ausfallübung und Freigabe in Stufen

1. **Im Repo:** [Teststrategie](../reference/testing.md) um die neuen Sperren und Diagnosen ergänzen. Policy-Matrix für alle in 6.8 genannten Operationen auf Besitzer, Standby und ungebundener Kontroll-VM prüfen. Go, Vet, Race, Zustandsmodell mit zweimaliger Recovery und gezielte Mutationen ausführen. Auf demselben Stand die 17 HA-Fälle, 100 Initialisierungen, DRBD-Suiten und Restore-Matrix mit getrennten Logs abnehmen. Keine verworfenen Fehlversuche in der Auswertung.
2. **Im freigegebenen Labor:** Beide Richtungen mit echter unabhängiger Abschaltung, verhinderter Wiederinbetriebnahme und isoliertem Boot testen. Auch Ausfall des Managementpfads, vorherige Partition, Witness-Verlust und Fehler während Resync nachstellen. Aus einem externen Client Schreibbestätigungen und Anwendungsverfügbarkeit protokollieren. Gemäß 6.9 mindestens fünf Durchläufe je Szenario. Für eine erlaubte Übernahme dürfen keine bestätigten Transaktionen fehlen. Bei unklarem Stand ist die verweigerte Übernahme das erwartete Ergebnis. Backup-Restore separat am Sicherungszeitpunkt bewerten.
3. **Zwei unabhängige Reviews:** Denselben Stand mit Messdaten prüfen lassen. Ein Review verfolgt Schreibberechtigung, Fencing, Versionswechsel und Rückweg. Das andere verfolgt Restore, Alarme, Ausfalltests und Bedienfehler. Befunde mit Regressionstest schließen und betroffene Versuche wiederholen. Ohne reale Abschaltprobe bleibt die Kennzeichnung „nur Labor“ bestehen.
4. **Einzelpilot nach gesonderter Zustimmung:** Genau eine entbehrliche VM aufnehmen. Mindestens einen vollständigen Policy-Zyklus mit Restore-Test, einen geplanten Wechsel und die Rückkehr zum redundanten Zustand beobachten. Erst nach Auswertung mit dem Betreiber über weitere VMs entscheiden. Keine automatische Übernahme oder automatische Ausweitung.

**Rückweg:** Bei widersprüchlichen Eigentumsbelegen, fehlenden Schreibbestätigungen oder unbrauchbarem Restore die Ausweitung stoppen. Keine Kopie verwerfen. Bei eindeutigem Besitzer und gesundem Satz die VM kontrolliert stoppen, `disable` mit aktueller Generation ausführen, lokale Rückkopie und Start prüfen, erneut stoppen und frisch sichern. Erst nach verifiziertem Restore und separater Freigabe `purge` ausführen. Bleibt die Eigentümerschaft ungeklärt, ausschließlich isoliert aus einem geprüften Backup wiederherstellen. Kein Downgrade mit offenen Aufträgen oder aktiven Bindungen.

##### Softwareabnahme am 26./27. Dezember 2026: nur Labor

Der Testcluster lief mit DRBD 9.2.21, Kernel 6.12.122 und Firecracker in QEMU. Die 51 Policy-Fälle, neun Zustandsmodelle mit je 500 Fällen (Seed 42), 56 Mutationen, Alarmregeln und die Start- und Standby-Sperren des Vorgängerstands bestanden. Beide Serien mit jeweils 100 frischen Ressourcen erreichten `owned` und bestätigten `purge` auf allen drei Knoten.

Alle 17 Clusterfälle bestanden nach beiden Reviews in einem zusammenhängenden Lauf von 94 Minuten. Die acht Fälle mit kontrolliertem Schreibende lieferten zusammen 1.925 Transaktionen. Die aus Boot-ID und Sequenznummern berechneten Prüfsummen stimmten mit beiden Journalen überein, die 64 Disk-Prüfsummen paarweise. Bei der Rückkehr zur lokalen VM unterschied der Test einen älteren, lesbaren Stand von der frischen Sicherung. Die importierte Kopie blieb beim Vergleich beider Journale gestoppt.

Der separate Live-Rejoin-Test brach zunächst bei 94,21 % Resync nach 150 Sekunden ab. Nur wenn die Summe der ausstehenden Daten auf beiden Disks einen neuen Tiefstand erreicht, verlängert der Test die Frist auf höchstens 300 Sekunden insgesamt. Ein Nachlauf bekam innerhalb von zwei Stunden keinen QEMU-Platz. Der nächste bestand in beiden Richtungen (A → B: 4.017, B → A: 4.247 Transaktionen), einschließlich Gaststopp, Besitzer- und Zielverlust sowie UUID-Wechsel beim Verbindungsaufbau. Die Fristen im Produkt blieben unverändert.

Die Zeiten messen jeweils einen Restore bis zur SQL-Prüfung auf einem separaten Host. Sie sind keine garantierten Wiederanlaufzeiten.

| Store | Gestoppt | Live, manuell | Live, Policy |
| --- | ---: | ---: | ---: |
| Verzeichnis | 11,163 s | 12,220 s | 12,398 s |
| SSH | 11,269 s | 11,976 s | 14,117 s |
| S3 | 8,790 s | 12,123 s | 11,921 s |

**Fehlversuche und Nachläufe:** Der erste reguläre Clusterfall erwartete nach `disable` noch das HA-Netzprofil. Nach Korrektur bestand der komplette Fall. Der während der Ausführung geänderte Shell-Treiber brach nach dem letzten Szenario mit einem Syntaxfehler ab. Die erste Auswertung mit dem korrigierten Einzelfall ergab 1.926 Transaktionen. Beide Reviews beanstandeten den mehrdeutigen Erfolgsmarker. Der Treiber prüft jetzt Richtung und Szenario exakt. Er wies vertauschte Abbruchpunkte, eine falsche Richtung und einen fremden Erfolgsmarker zurück. Für den anschließenden 17er-Lauf wurden Patch und Dateiprüfsummen lokal archiviert und nach dem Lauf abgeglichen. Die sechs Restore-Läufe stammen aus der ersten Serie; ihre Protokolle bestanden die erneute Auswertung. Für die früheren Einzelläufe liegt kein vollständiges Dateimanifest vor.

Die Mutationsprüfung brauchte korrigierte Fixtures, passende Untertestnamen und das normale CI-Profil ohne Nightly-Seed. Beim Race-Lauf reichte der freie Platz im parallel genutzten `tmpfs` nicht aus. Auf der Orb-Disk traten ein Paket-Timeout, Modellfehler ohne Diagnose und ein Timeout der Gastbereitschaft auf. Die betroffenen Pakete `store` und `provision` bestanden anschließend seriell im freien `tmpfs`. Die Ursache der Modellfehler auf der Orb-Disk bleibt ungeklärt.

Die physische Abschaltprobe, die große Lastmatrix und der gesondert freizugebende Einzelpilot stehen aus. Die Softwareabnahme erlaubt keine automatische Übernahme.

<a id="63f"></a>

### 6.11. Phase 6.3f: HA vorbereiten, während die VM läuft

**Entscheidung:** Pre-Copy in beiden Richtungen. Bei `enable` schreibt die laufende VM weiter auf ihre lokalen Disks, während srv neue DRBD-Replikate befüllt. Bei `disable` schreibt sie weiter über DRBD, während srv separate lokale Disks vorbereitet. Die Quelle bleibt bis zur Übergabe maßgeblich. Bestehende Befehle und die Freigabegrenzen aus 6.3e.5 bleiben unverändert. Alle folgenden Schnittstellen sind Entwürfe.

#### 6.3f.1: Zwei Kosten getrennt messen

Heute verlangt [der Dienst](../../internal/service/ha_change.go) eine gestoppte VM. Bei `enable` reserviert er neue LVs, wartet auf den initialen DRBD-Abgleich und kopiert dann den Gastinhalt über den Primary. [Der Runner](../../internal/vmrunner/ha_copy.go) liest die volle logische Größe, schreibt auch Nullblöcke, synchronisiert und liest das Ziel vollständig zurück. Für eine 100-GiB-Disk liest er also 200 GiB. `disable` kopiert in Gegenrichtung. [Bei `retire`](../../internal/vmrunner/ha_apply.go) öffnet srv die lokalen Pfade erneut und prüft den vollständigen Digest vor Freigabe. Damit liest er insgesamt 300 GiB. Die Angaben zählen logische Lesezugriffe ohne DRBD-Erstabgleich.

Den **initialen DRBD-Abgleich zwischen den Datenhosts** und die **Befüllung aus der lokalen VM** separat messen. Pre-Copy verschiebt beide vor den Stopp. Weniger Schreibvorgänge beim Befüllen garantieren weder einen sparsamen DRBD-Erstabgleich noch einen dünn belegten Peer. Bei 1 TiB logisch und 50 GiB belegt können daher weiterhin 1 TiB über den Datenlink gehen.

**Offline-Messbasis:** Fünf Durchläufe mit `drbd-runner --init-stress 5` unter QEMU/KVM, DRBD 9.2.21, je eine neue Ressource in denselben drei Gästen. Die 56 MiB Nutzdaten verteilen sich auf zwei Btrfs-Images (16 und 20 MiB), ein Thin-LV (12 MiB) und ein abgehängtes Thick-LV (8 MiB). Alle vier Disks enthalten Daten. Quelle A repliziert von Thick nach Thin auf B. Die Tabelle zeigt Mediane auf A.

| Messfenster | Dauer | Gesendet | Geräte gelesen | Geräte geschrieben |
| --- | ---: | ---: | ---: | ---: |
| Bootstrap bis `synced` auf A | 2,056 s | 58,58 MiB | 66,0 MiB | 1,13 MiB |
| `copy` inklusive Rücklesen | 1,881 s | 59,17 MiB | 30,5 MiB | 56,49 MiB |
| `restore` inklusive Rücklesen | 1,245 s | 0 MiB | 66,5 MiB | 56,93 MiB |
| `retire` mit erneuter lokaler Prüfung | 0,810 s | 0 MiB | 24,5 MiB | 0,71 MiB |

Der Erstabgleich und die Befüllung senden hier jeweils ungefähr eine Diskgröße. Die private Netzwerkkarte zählt auch Protokoll- und Witness-Verkehr. Die virtuellen Geräte zählen Metadaten mit, während Cache-Treffer keine Gerätelesezugriffe erfordern. Der logische Vollscan bleibt deshalb auch bei kleineren Gerätewerten bestehen. Die Zeiten enthalten Runner-Prüfungen, beim Bootstrap auch die abgewiesene Wiederholung. Sie messen weder die gesamte VM-Unterbrechung noch den Durchsatz auf echter Hardware.

**Backup und Kopie bleiben getrennt.** Weder `enable` noch `disable` erzeugt ein lokales Backup. Vor der Übergabe bleibt die Quelle maßgeblich. Danach gilt nur der bestätigte Besitzer. Die reguläre Offsite-Policy läuft unabhängig davon. Erst `purge` erstellt ein [frisches lokales Backup](../../internal/provision/ha_backup.go) und prüft es vollständig gegen die ausgemusterten Disk-IDs und Größen. Schlägt die Prüfung fehl, bleiben die Replikate erhalten.

#### 6.3f.1a: Variante B für neue Replikate prüfen

**Entscheidung für `enable`:** Den Erstabgleich nur bei nachweislich identischen, genullten Nutzdatenbereichen überspringen. Dann direkt über den Primary mit Protocol C befüllen. Keine lokale Vorbefüllung vor dem Attach. Bis zur Abnahme bleibt der produktive Bootstrap unverändert.

1. Beide Runner binden ausschließlich neu angelegte LVs an Auftrag, LV-UUID und Nutzgröße. Thick verlangt vollständiges Nullsetzen mit Flush, Thin ein frisches Volume ohne übernommene Mappings und eine belegte Nullgarantie. Die heutige Stichprobe am Anfang und Ende reicht dafür nicht. Fehlt ein Nachweis, vor jeder Bitmap-Änderung den regulären Erstabgleich wählen.
2. Vor dem ersten `new-current-uuid --clear-bitmap` den gesamten Satz auf beiden Datenhosts dauerhaft als `initializing` sperren. Witness zuerst verbinden und für jedes Volume die frische DRBD-Generation und beide Verbindungen prüfen. `UpToDate` allein erlaubt weder Start noch Übernahme. Bei unklarem Ergebnis, Teilabschluss oder Verbindungsverlust gesperrt bleiben. Kein erneutes Löschen der Bitmap, kein Wechsel des Verfahrens auf demselben angefangenen Satz. Die Original-VM bleibt maßgeblich.
3. Nach der Befüllung und dem Flush den vollständigen Stand gegen den Quellindex prüfen. Im Pilot beide Replikate unabhängig lokal zurücklesen und nur die Digests übertragen. Erst danach darf die Vorbereitung in die Folgerunden gehen. Die Startfreigabe bleibt an die endgültige Übergabe gebunden.

Im Drei-Knoten-Test Thin/Thin, Thick/Thick und gemischte Pools mit dichten und dünn belegten Quellen gegen 6.3f.1 messen. Gegenproben: abweichender Block mitten im Ziel, verlorene Antwort zwischen zwei Volumes, Neustart, Peer- oder Witness-Ausfall und Abbruch beim Kopieren. Kein unvollständiger Satz darf startbar sein. Netzwerk, Geräte-I/O, Nullung und Verifikationszeit getrennt ausweisen.

**Umsetzung im [QEMU-Pilot](../../internal/vmrunner/ha_init_pilot.go):** Nur der Test-Build `srv_qemu_ha_runner` kennt Variante B. Beide Runner legen je vier LVs neu an. Bei Thick liest jeder Runner vor dem Attach alle 56 MiB Nutzdaten und prüft sie auf Nullen. Bei Thin prüft er die Zuordnungen im Device Mapper. Der reguläre Erstabgleich braucht keinen Nullnachweis. Die Produktionsprüfungen binden die Allokation an Auftrag, Pool, LV-UUID und Größe.

**Thin-Nachweis vor `create-md`:** Der Runner prüft Poolzustand, Zeroing und LV-Beziehungen. Er öffnet jedes Gerät exklusiv und führt `fsync` aus, weil gepufferte Änderungen bereits lesbar sein können, bevor das erste Mapping existiert. Über Major und Minor des offenen Geräts prüft er die aktive Tabelle: genau ein Thin-Target über das ganze LV, passende Pool-UUID und Thin-ID, kein externer Ursprung. Nur `0 <LV-Sektoren> thin 0 -` belegt, dass [der Kernel für jede Leseanforderung Nullen liefert](https://github.com/gregkh/linux/blob/v6.12.122/drivers/md/dm-thin.c#L1905-L1944). Die physische Belegung des Pools oder ein gerundetes `Data%` reicht dafür nicht.

Bei fehlendem `dmsetup`, unbekanntem Ausgabeformat oder vorhandenen Mappings wählen beide Hosts den regulären Abgleich. Fehler bei Identität, Poolzustand, Flush oder Befehlsausführung brechen den Versuch ab. Der Pilot schließt die Geräte vor `drbdmeta`, das sie selbst exklusiv öffnen muss. Bis zum Attach verhindert allein der serielle Testablauf weitere Schreibzugriffe. Im produktiven Betrieb muss srv diese Sperre über die gesamte Übergabe gewährleisten.

Nach der Witness-Verbindung und der Prüfung beider frischen Generationen schreiben beide Runner `Pending=initializing` in ihre Journale. Erst nach beiden Bestätigungen beginnt A. Vor jedem einzelnen Clear prüft A die Generation des betreffenden Volumes und die Verbindungen. Ein durchgehender `events2`-Leser auf A merkt sich beobachtete Unterbrechungen bis zur Synchronisierung. Die Beobachtung und der Kernelbefehl sind nicht atomar.

Beide Varianten verwenden denselben Kopierpfad mit Quellindex, Flush und Rücklesen auf dem Primary. Für eine unabhängige Gegenprüfung baut der Test DRBD ab und berechnet auf jedem Host den Index direkt aus den lokalen Nutzdaten, ohne interne DRBD-Metadaten. Nur die Digests gehen an den Testtreiber. **Auch ein erfolgreicher Pilot gibt die VM nicht frei.** Die Testgäste samt Journal und Replikaten werden verworfen. Eine unterbrechungsfreie Prüfung bei weiter verbundenem DRBD und eine produktive Übergabe sind damit nicht nachgewiesen.

**Neun Gegenproben mit DRBD 9.2.21:** Ein fremder 4-KiB-Block in der Mitte des zweiten LV erzwang den normalen Abgleich. Beide Hosts bestätigten danach den Nullstand noch vor der Gastkopie. Nach dem ersten Clear endete einmal der Runner ohne Antwort, einmal verloren alle drei Gäste den Strom. Vier weitere Fälle trennten den Datenpeer oder den Witness, darunter zwei Wiederverbindungen nach dem ersten bzw. letzten Clear. Der echte Kopierpfad brach nach 4 MiB ohne gültigen Digest ab und lehnte die Wiederholung ab. Im letzten Fall stimmten zunächst beide lokalen Indizes mit der Quelle überein. Nach gezielter Beschädigung auf B wich dessen Digest ab. Beide Hosts verweigerten in allen Fällen lokalen Start, HA-Start und Übernahmeprüfung.

**Referenzmessung vor dem Thin-Fast-Path (Vollscan auf beiden Hosts):** [`drbd-runner --init-pilot 5`](../reference/testing.md) startete für jedes Verfahren fünf frische Cluster je Kombination, mit wechselnder Reihenfolge. Alle 60 Kopien ergaben je zwei mit dem Quellindex identische Digests. Dicht bedeutet 56 MiB Daten, sparse 4 MiB Daten auf 56 MiB logischer Größe. Die Tabelle zeigt Mediane. Der Bootstrap endet bei `synced` auf A. Die Nullprüfung umfasst beide Hosts nacheinander. Die damaligen Schreibwerte addieren die beiden Messfenster für Bootstrap und Kopie, ohne die anschließenden Synchronisierungsprüfungen auf B.

| Quelle → Ziel | Belegung | Bootstrap regulär / Variante B | Nullprüfung Variante B | Ziel schreibt regulär / Variante B |
| --- | --- | ---: | ---: | ---: |
| Thin → Thin | dicht | 1,092 / 0,158 s | 1,155 s | 112,68 / 112,50 MiB |
| Thin → Thin | sparse | 1,088 / 0,166 s | 1,257 s | 112,69 / 112,49 MiB |
| Thick → Thick | dicht | 1,090 / 0,155 s | 1,237 s | 112,12 / 56,10 MiB |
| Thick → Thick | sparse | 1,094 / 0,179 s | 1,306 s | 112,13 / 56,10 MiB |
| Thick → Thin | dicht | 1,093 / 0,168 s | 1,245 s | 112,69 / 112,47 MiB |
| Thick → Thin | sparse | 1,092 / 0,170 s | 1,282 s | 112,76 / 112,47 MiB |

**Netzwerk:** Über alle 30 Paare sank der Median der auf A gesendeten Bytes für Bootstrap und Kopie von 117,74 auf 59,18 MiB. Der Bootstrap allein sank von 58,58 MiB auf 6,92 KiB. Die Kopie überträgt weiterhin auch Nullen. Auf einem Thin-Ziel verlagerte sich die Schreiblast vom Erstabgleich zur ersten Befüllung. Die virtuellen Gerätezähler belegen keine Einsparung auf dem physischen Medium.

**Lokale Kosten:** Die eigentliche Nullung (`BLKZEROOUT`, ohne den in der Allokation enthaltenen Flush) brauchte auf beiden Hosts zusammen je nach Messreihe 0 ms bei Thin/Thin, 2,0–2,4 ms bei Thick/Thin und 4,2–4,6 ms bei Thick/Thick. Die anschließende Nullprüfung las einschließlich Identitätsprüfungen und Metadaten 6,0 / 68,5 / 131,0 MiB von den virtuellen Geräten in derselben Reihenfolge. Logisch prüfte sie immer 112 MiB. Die Kopie einschließlich Primary-Rücklesen dauerte regulär 1,536 s und mit Variante B 1,616 s. Die zusätzliche lokale Verifikation beider Replikate dauerte 1,153 bzw. 1,100 s.

**Fazit:** Die Summe aus Nullprüfung, Sperre, Bootstrap, Kopie und zusätzlicher Verifikation stieg im paarweisen Vergleich im Median um 315 ms. Nur 5 von 30 Paaren waren schneller. Das sind ausgewählte Messfenster ohne Allokation, Attach und Abbau, keine VM-Ausfallzeit. Variante B spart zuverlässig Netzwerk im Pilot. Vor einem produktiven Standard die Prüfungen beider Hosts parallel messen und den Zielpool berücksichtigen. Die kleine QEMU-Matrix erlaubt keine Hochrechnung auf große Disks oder reale Leitungen.

**Nachmessung mit Thin-Fast-Path:** Alle 73 Drei-Knoten-Fälle bestanden. Zusätzlich zu den neun Gegenproben liefen eine saubere Thin/Thin-Kopie, zwei Fälle ohne `dmsetup` (einmal A, einmal B) und ein gepufferter 4-KiB-Schreibzugriff auf B. Unmittelbar vor `fsync` meldete DM noch `thin 0 -`. Der Runner verwarf danach den Nullnachweis. In allen drei neuen Rückfallfällen bestätigten beide Hosts nach regulärem Abgleich den Nullstand durch vollständiges Lesen. Alle 60 Benchmark-Kopien bestanden beide lokalen Digest-Vergleiche.

Je Zeile zehn Paare, je fünf mit dichter und dünner Belegung. Die Scanmenge zählt nur die Nutzdaten beider Nullprüfungen. Die Prüfzeiten vergleichen zwei getrennte Messreihen mit Variante B. Die letzte Spalte zeigt dagegen den Median der paarweisen Zeitdifferenzen zwischen Variante B und regulärem Erstabgleich im neuen Lauf, mit denselben Zeitfenstern wie oben.

| Replikate A/B | Scan vorher → jetzt | Nullprüfung vorher → jetzt | Ziel schreibt regulär / B, durchgehend bis zum letzten Sync | Zeit B minus regulär |
| --- | ---: | ---: | ---: | ---: |
| Thin/Thin | 112 → 0 MiB | 1,185 → 1,157 s | 112,72 / 112,54 MiB | −542 ms |
| Thick/Thin | 112 → 56 MiB | 1,251 → 1,201 s | 112,74 / 112,47 MiB | +393 ms |
| Thick/Thick | 112 → 112 MiB | 1,268 → 1,325 s | 112,13 / 56,11 MiB | +437 ms |

Variante B übertrug im Median 59,18 statt 117,74 MiB und war in 7 von 30 Paaren schneller, alle bei Thin/Thin. Über alle Paare betrug der Mehraufwand im Median 378 ms. Bei Thin/Thin schwankte allein der reguläre Bootstrap zwischen 1,095 und 3,118 s. Den Zeitvorteil von 542 ms kann man daher nicht dem entfallenen Scan zuschreiben. Belegt ist, dass die Thin-Nullprüfung ohne Nutzdatenlektüre auskommt. Die Identitätsprüfungen und Metadatenabfragen bleiben nötig.

#### 6.3f.2: Pre-Copy in beiden Richtungen im Testcluster nachweisen

Der [QEMU-Pilot](../reference/testing.md) mit Firecracker, zwei Datenhosts und Witness kopiert in beiden Richtungen. Die Tabelle zeigt die **logisch geschriebenen MiB** eines vollständigen Durchlaufs je Richtung. Die Zeiten messen verschiedene Abschnitte und erlauben keinen Vergleich der Ausfallzeit.

| Quelle → Ziel | Größe | Live 1 | Live 2 | Gestoppt | Messfenster ab Stoppanforderung |
| --- | ---: | ---: | ---: | ---: | --- |
| Lokal → DRBD Thin/Thin | 56 MiB | 56 | 20 | 20 | 1,232 s bis zum Quelldigest, vor `down` und beiden Replikatprüfungen |
| HA auf A → lokale RAW-Dateien | 96 MiB | 52 | 24 | 28 | 5,048 s bis zur Prüfung beider Gastprotokolle |
| HA auf B nach Switch → lokale RAW-Dateien | 96 MiB | 52 | 24 | 28 | 4,964 s bis zur Prüfung beider Gastprotokolle |

**Hinweg:** Der Test startet die lokale VM außerhalb des verwalteten Runners. Während des einmaligen Bootstraps aus 6.3f.1a bestätigt sie vier weitere Schreibvorgänge. Zwischen Transaktionen erzeugt der Test Reflinks der beiden Btrfs-Dateien und einen schreibgeschützten Thin-Snapshot. Das abgehängte Thick-LV bleibt unverändert. Während jeder Live-Kopie schreibt der Gast erneut. Nach dem Stopp prüft der Test alle sieben Bestätigungen auf Root und beiden angeschlossenen Datenvolumes. Nach `down` müssen beide lokalen Replikat-Digests dem Quelldigest entsprechen. Der HA-Satz bleibt für Start und Übernahme gesperrt.

**Rückweg:** Der Besitzer liefert den Live-Snapshot erst nach bestätigtem Auftauen. Nach dem Stopp liest der Pilot direkt über den bestehenden HA-Backup-Pfad. Auf beiden Hosts prüft er Root und Datenvolume gegen extern gespeicherte Transaktionen und Schreibproben. Der Wechsel von A nach B erhält die bestätigten Daten. Die privaten RAW-Dateien bleiben außerhalb der VM-Registrierung.

**Gegenproben:** Auf dem Hinweg liest der Test vor jedem weiteren Gastschreiben die vier Originaldisks unabhängig vom Kopierer und vergleicht deren SHA-256-Werte nach der Live-Runde mit den Zielen. Ein Testlauf mit dem aktiven Thin-LV statt des Snapshots scheiterte wie erwartet in Runde eins. Auf dem Rückweg muss jede Folgerunde bei dieser Last weniger schreiben als die Erstbefüllung desselben Auftrags. Schon diese lässt Nullblöcke aus.

**Abbruch:** Je ein `SIGKILL` nach dem ersten geänderten Block der ersten und zweiten Runde, auf dem Rückweg jeweils auf A und B. Dort liest der Test die letzten bestätigten Proben vor dem nächsten Überschreiben zurück. Die Quelle bestätigt danach weitere Schreibvorgänge. Ein neuer Runner prüft die Sperren und muss den Thin-Snapshot bei falscher UUID erhalten. Erst mit passender UUID, Auftrag und Ursprung darf er ihn entfernen. Auf dem Rückweg prüft der Testcontroller nach vertauschter Zuordnung die unveränderten Geräte- und Inode-Nummern und nach beiden gültigen Aufräumversuchen die Abwesenheit der Ziele. Der Pilot simuliert weder den Verlust des Controllers noch eine produktive Übergabe.

**Verbleibende Vollscans:** Der [gemeinsame Kopierer](../../test/qemu/hacopy/round.go) liest pro Runde die ganze Quelle und das ganze Ziel, schreibt nur abweichende 4-MiB-Blöcke einschließlich Nullen und liest das Ziel nach dem Flush für SHA-256 erneut. Das gilt auch nach dem Stopp für Btrfs, Thin und Thick. Auf dem Hinweg kommen der separate Quelldigest und je ein Vollscan der beiden Replikate hinzu. Die Optimierung der Lesezugriffe folgt in 6.3f.4.

#### 6.3f.3: Pre-Copy als eigener Auftrag ohne zweite VM-Identität

**Umgesetzt bis Runde 0.** Der [Dienst](../../internal/service/ha_precopy.go) prüft beide Datenknoten vor der ersten Reservierung. Er speichert den Auftrag in [SQLite](../../internal/store/ha_precopy.go) und reserviert dann den lokalen und den entfernten [Runner](../../internal/vmrunner/ha_precopy.go). Bei `enable` reserviert die Gegenstelle zusätzlich Namen und Netzidentität. Bei `disable` behält sie den Standby-Beleg für die Notübernahme. Nach bestätigtem Fencing verwirft der Runner die passende Vorbereitung vor der Promotion.

`running` mit Schritt `preparing` bestätigt die Reservierung. Ab 6.3f.4 startet `sync` bei `enable` eine Kopierrunde. Ab 6.3f.5 unterstützen beide Richtungen `sync` und `commit`. Nach einem Dienstneustart markiert srv offene Aufträge als `recovery_required`. Nach dem Abbau der Kopierziele schließt ein expliziter Abbruch zuerst die Gegenstelle, dann den lokalen Runner und zuletzt die lokale Datenbank. Nur die Quelle speichert die Abbruch-ID des Administrators. Beide Runner leiten ihren Abbruchbeleg aus dem vorbereiteten Auftrag ab. Damit kann eine fremde Anfrage mit derselben Abbruch-ID auf der Gegenstelle den Abbruch nicht verhindern. Die Runner merken sich auch einen Abbruch vor der Reservierung. Fehlt der Quellauftrag ganz, bleibt die Runner-Sperre bestehen.

Fällt der Besitzer während einer `disable`-Vorbereitung aus, prüft der zurückkehrende Host beim Rejoin die Übernahme, den bisherigen Besitzer und die genaue Reservierung. Die Vorprüfung ändert nichts. Erst bei der Isolation schließt der Runner die Vorbereitung. SQLite setzt den Auftrag und einen eventuell unterbrochenen Abbruch auf `aborted` und übergibt die Sperre in derselben Transaktion an den Rejoin. Der alte Besitzer erhält dazwischen keine Startfreigabe. Die folgenden Kopier- und Übergabeschritte sind Zielzustände für 6.3f.4 und 6.3f.5.

Die [SSH-API](../reference/ssh-commands.md#provision-and-retire-a-replica-set) bleibt die CLI, unabhängig von `srv-front`. `ha plan NAME --to B --pre-copy` zeigt rein lesend die Kosten pro Disk. `ha enable NAME --to B --pre-copy --request-id ID` und `ha disable NAME --pool local --generation G --pre-copy --request-id ID` bereiten nur vor. `ha sync ID`, `ha commit ID` und `ha abort ID` beziehen sich auf genau diese Vorbereitung. Jede neue Aktion erhält eine eigene Request-ID und die erwartete Kopierrunde. Bei Antwortverlust dieselbe ID und dieselben Parameter wiederverwenden. `ha operation ID` liefert den letzten dauerhaften Stand. Ohne Opt-in gilt weiterhin der gestoppte Pfad.

- [Store](../../internal/store/ha.go) und Runner-Journal um eine versionierte Vorbereitung erweitern. Auftrag an Richtung, VM-Inkarnation, Boot-/Start-ID, beide Hosts, Topologie, Ressource, HA-Generation, geordneten Disk-Satz samt abgehängten Volumes, Claims, Konfiguration und Backup-Reihe binden. Kopierrunde und HA-Generation getrennt zählen. Identische Wiederholung liefert den Beleg, abweichende Parameter sperren. Alte Dienste oder Runner vor Reservierung ablehnen. Kein Downgrade mit offenem Auftrag.
- Die heutige `BeginHAEnable`-Sperre für gestoppte VMs beibehalten. Die Vorbereitung erlaubt nur den bereits laufenden Schreiber. Beide Runner sperren parallelen Start, Autostart, Migration, RAM-Zustand, Storage-Änderungen, konkurrierende Sicherung und HA-Wechsel. Stop bleibt möglich und hat Vorrang. Ein unerwartetes Gastende ist kein Commit. Bei `disable` darf die Vorbereitung Notfall-Fencing nicht verhindern: vor Übernahme verwerfen bzw. sperren, niemals aus einer Teilkopie starten.
- Migrationsverfahren aus [Pre-Copy](../../internal/provision/precopy.go), [LV-Snapshots](../../internal/vmrunner/migration_lv.go), [Blockindizes](../../internal/vmrunner/migration_index.go) und [diskhash](../../internal/diskhash/diskhash.go) nutzen. Keine zweite SSH-Datenstrecke: Der lokale Runner schreibt über den gepinnten Primary, DRBD repliziert per Protocol C. Keine Import-VM, keine geerbten Backup-Parents. Eigene Limits für lokale I/O und DRBD-Abgleich ausweisen. Ein srv-Streamlimit begrenzt den Kernel-Datenlink nicht automatisch.

| Dauerhafter Stand | Erlaubter Schreiber und nächster Beleg |
| --- | --- |
| `preparing` | Nur der ursprüngliche Gast. Kapazität und alle Sperren prüfen. Neue Geräte mit dem bestehenden Witness-first-Verfahren initialisieren. Kein Boot vom vorbereiteten Satz. |
| `copying` → `prepared` | Nur der ursprüngliche Gast. Vor dem ersten Zielschreiben `dirty` mit Runden-ID persistieren. Erst nach Flush, Rücklesen und Gesundheitsprüfung den gesamten Satz samt Index bestätigen. |
| `stopping` → `stopped` | Vor dem Stop Startwunsch und Stop-ID sichern. Erst nach bestätigtem Prozessende, fehlenden offenen Schreibern und erneuter Identitätsprüfung die letzte Runde beginnen. |
| `finalizing` → `verified` | Kein Gast. Alle Disks vom selben gestoppten Stand abgleichen, Quell- und Ziel-Digest vergleichen, Zielgeräte erneut öffnen und Bindungen bestätigen. |
| `committing` → `completed` | Vor dem ersten Freigabeschritt Entscheidung dauerhaft festhalten. Bei Enable zuerst Standby-Belege, dann Eigentum. Bei Disable erst `demote`, `down` und `retire`, dann lokale Freigabe. Start höchstens einmal über die gebundene Start-ID. |
| `aborting` → `aborted` oder `recovery_required` | Vor der Entscheidung nur zur nachweislich unveränderten Quelle zurück. Nach unklaren Nebenwirkungen keine Startfreigabe aus SQLite allein. |

#### 6.3f.4: Datenpfad und Unterbrechungsbudget

**Umgesetzt für laufende lokale VMs bis `prepared`.** Der [Dienst](../../internal/service/ha_round.go) prüft die drei Runner und richtet beim ersten `sync` neue Replikate mit dem regulären Witness-first-Verfahren ein. Der Nullgeräte-Pilot bleibt getrennt. Der [Runner](../../internal/vmrunner/ha_round.go) prüft Gaststart und Geräte, hält die DRBD-Geräte während der Kopie exklusiv offen und speichert deren Kernel-Sequenznummern. Zwischen Runden gilt die Betriebsvoraussetzung, dass nur srv die Geräte verwaltet. Die Live-Stände verschiedener Disks entstehen nacheinander. Sie sind weder ein startfähiger Satz noch ein Ersatz für ein Backup.

Vor der ersten LV-Anlage reservieren beide Datenknoten Platz für ihre Replikate. Die Quelle berücksichtigt zusätzlich die Indizes, Btrfs-Kopien, Thin-Daten und -Metadaten sowie den Thick-COW-Bedarf. Reservierungen konkurrierender Aufträge zählen pro Dateisystem und physischem LVM-Ziel. Bei Thin belegt die LV-Anlage allein noch keinen Platz für die Nutzdaten. Deshalb meldet der Runner auch bei einem wiederholten Image-Transfer den möglichen Schreibbedarf an, bis der letzte zugehörige Sperrdeskriptor geschlossen ist. Externe Schreiber können den Pool trotzdem füllen.

Der [Kopierer](../../internal/vmrunner/ha_round_copy.go) schreibt in der ersten Runde auch Nullen. Danach übernimmt er nur bestätigte Hashes aus dem letzten Index. Für eingebundene Images vergleicht der Runner die geöffnete Datei mit dem Laufwerk im Firecracker-Jail. Vor dem Rücklesen verwirft er nach `fsync` den Seitencache des jeweiligen DRBD-Geräts mit `BLKFLSBUF`. Schlägt das fehl, bestätigt er die Runde nicht.

Der Runner veröffentlicht ein neues Ressourcenverzeichnis erst zusammen mit dem vollständigen ersten Beleg. Das gilt auch für einen Abbruch vor der Reservierung. Ein Absturz beim Schreiben hinterlässt so kein leeres Verzeichnis im aktiven Bestand.

Ein unterbrochener Schreibversuch sperrt weitere Runden. `abort` unterbricht eine laufende Kopie desselben Auftrags und derselben Runde. Nach Ende der laufenden I/O löst srv die Snapshot-Referenzen, stuft den Primary zurück und baut die Ressource auf allen drei Knoten ab. Es löscht nur eindeutig identifizierte neue LVs. Nach einem SQLite-Rollback dürfen die Runner-Belege den Abbau autorisieren, aber keine neue Kopie. Hat ein anderer Auftrag inzwischen dieselbe ID auf dem Peer belegt, bleibt sein Eintrag unangetastet. Fehlt ein erforderlicher Beleg, bleiben die Sperren bestehen.

`--sync-interval` startet die erste Runde automatisch und setzt die Mindestpause nach einer Bestätigung. Ohne Intervall löst nur `ha sync` eine Runde aus. `--max-downtime` bewertet ab der zweiten Runde die Zeit vom Kopierbeginn bis zur Bestätigung einschließlich Scan, Flush und Rücklesen. Die Schätzung berücksichtigt das Zeitverhältnis der Runden, einen weiteren Durchlauf, 50 Prozent Aufschlag auf den hochgerechneten Kopieranteil und 15 Sekunden Reserve für Shutdown, Übergabe und Start. **Die Reserve ist keine gemessene externe Bereitschaft.** Das Stop-Gate mit frischer Schlussrunde gehört zur Übergabe in 6.3f.5. Kein Timer darf die VM stoppen.

**Drei-Knoten-Test mit Firecracker und DRBD 9.2.21:** Der Gast nutzte ein Btrfs-Rootfs (80 MiB) und ein Thin-Volume (16 MiB). Zwei weitere Volumes blieben abgehängt: Thick (32 MiB) und Thin (24 MiB). Die Zeiten messen jeweils den ersten SSH-Aufruf bei laufendem Gast, keine Downtime.

| Runde | Quelle gelesen | Primary geschrieben und nach Flush zurückgelesen | Dauer |
| --- | ---: | ---: | ---: |
| Einrichtung und Vollkopie | 152 MiB | 152 MiB | 23,03 s |
| Gast schreibt auf beide Disks, je 4 MiB Zufallsdaten auf den abgehängten Volumes | 56 MiB | 28 MiB | 8,05 s |
| Thick: 4 MiB genullt, Thin: 4 MiB per Discard freigegeben | 36 MiB | 8 MiB | 7,48 s |
| Ohne weitere Änderung | 32 MiB | 0 MiB | 7,25 s |

Der Test prüfte vor jedem Bytevergleich die gelesenen Sektoren der DRBD-Geräte. Als Referenz dienten die Snapshots der beiden Gastdisks und die abgehängten Originale. In der letzten Runde las der Kopierer nur noch das Thick-Volume vollständig. Die Tabelle enthält keine zusätzlichen Lesezugriffe des Testprogramms.

Ein zweiter Auftrag mit 8 Sekunden Intervall meldete das Testbudget von 1 ms als überschritten. Nach Verkürzen des Parent-Index blieb die dritte Runde `dirty`, der Auftrag wechselte zu `recovery_required`. Auch nach einem SQLite-Rollback verweigerte srv weitere Kopien. Der explizite Abbruch erhielt den laufenden Gast mit unveränderter PID.

1. Vorab Platz für beide Replikate, lokale Originale, Parent und Kandidat, Indizes, Thin-Daten und -Metadaten bzw. Thick-COW reservieren. Für die erste Abnahme den vollständigen logischen Bedarf ansetzen. Nur neue, gesperrte Zielgeräte beschreiben.
2. Erste Runde aus unveränderlichen Quellen. Alle logischen Blöcke in den Quellindex einbeziehen. Nullbereiche nur überspringen, wenn das Ziel nachweislich Nullen liefert. Andernfalls explizit nullen. Kein ungeprüftes Discard. Ziel nach Flush vollständig über DRBD zurücklesen und separat indizieren. Identischer Digest und gesunder Satz auf beiden Knoten sind Pflicht. Kein zusätzlicher DRBD-Vollabgleich per srv über das Netzwerk.
3. Folgerunden: Thin über `thin_delta` zwischen gehaltenen Snapshots einschließlich entfallener Mappings. Bei Btrfs den Änderungsnachweis gegen den fixierten Snapshot der letzten bestätigten Runde führen. Einen Send-Stream niemals auf ein Blockgerät schreiben. Ohne vollständigen Nachweis Datei bzw. Thick-Snapshot vollständig gegen den Index lesen. `SEEK_DATA` erkennt keine Änderungen zwischen zwei Ständen. Pro Disk Leseaufwand und tatsächlich zu schreibende Bytes getrennt angeben.
4. Kandidaten auf Hashblockgrenzen erweitern, am Diskende begrenzen und auch Nichtnull → Null anwenden. Unveränderte Zielhashes nur aus einem verifizierten Ziel-Parent bei lückenlos exklusivem Zugriff übernehmen. Geänderte Blöcke nach Flush unabhängig zurücklesen. Vor und nach jeder Runde Geräteidentität, Primary, Quorum, Witness, beide Datenstände und ausstehende Bytes prüfen. Bei unterbrochener In-place-Runde gilt der alte Zielindex nicht mehr. Neu vollständig abgleichen oder vor dem Stopp abbrechen. Kein blindes Fortsetzen nach Reboot oder Wechsel des Primary.
5. Optionales Sync-Intervall, manuelle Schlussrunde und Downtime-Schätzung aus der Migration übernehmen. Unmittelbar vor Stop eine frische Runde verlangen. Schätzung umfasst Shutdown, verbleibende Scans, Delta, Flush, Rücklesen, Übergabe und Boot bis zur externen Bereitschaft. Bei fehlender Messbasis, nicht konvergierender Last oder Budgetüberschreitung vor Stop weiterlaufen lassen. Keine automatische Offline-Vollkopie. Nach Stop hat Datenintegrität Vorrang vor dem Zeitbudget.

#### 6.3f.5: Rückweg und Störungen

**Übergabe:** Nach mindestens einer bestätigten Runde misst [ha commit](../../internal/service/ha_commit.go) eine frische Live-Runde. Fehlt die Schätzung, konvergiert die Kopie nicht oder überschreitet sie das Budget, bleibt die VM aktiv. Ein neuer Versuch braucht die inzwischen bestätigte Rundennummer und eine neue Request-ID. Nur der explizite Commit darf die VM herunterfahren. Der [Store](../../internal/store/ha_precopy_commit.go) speichert den Fortschritt am Auftrag und am Beleg der Anfrage in derselben Transaktion.

**Enable:** Der [Runner](../../internal/vmrunner/ha_handoff.go) prüft den gestoppten Gast, seine Originaldisks und den Zielinhalt seit 6.3f.8 inkrementell. Sobald der Runner die Schlussrunde versiegelt hat, verweigert er den Abbau. Peer und Witness bestätigen zuerst `adopted`. Erst nachdem die Quelle den Besitzer dauerhaft gespeichert hat, wechselt zuerst der Witness und dann der Peer auf `standby`. Bis dahin ist die Notübernahme gesperrt. Bei Antwortverlust ab `finalizing` denselben Commit mit ursprünglicher Rundennummer wiederholen. Das gilt auch bei ausstehender Aktivierung nach `completed`. Nur der Aufruf, der den Journalwechsel abschließt, darf den Gast automatisch starten. Nach einem Verbindungsabbruch den Gastzustand separat prüfen.

**Ab `committing`:** Bei widersprüchlichen Belegen beide Startwege blockieren. Erst Store, beide Runner, Witness und DRBD-Zustand abgleichen. Nach erteilter HA-Schreibberechtigung gelten die lokalen Originale als veraltet, auch wenn die Startantwort fehlt. Kein Zurückschalten auf diese Disks. Den bestätigten Besitzer wiederherstellen oder den regulären Rückweg ausführen. Bei unklarer Historie gilt das [Fencing-Runbook](../tasks/drbd-ha.md).

**Disable:** Auch nach einem Switch ist nur der aktuelle Primary die Quelle. Die Live-Runde benötigt eine Freeze-Policy mit `--ha-v1`. Erst nachdem der Gast wieder schreiben darf, liest der [Runner](../../internal/vmrunner/ha_return.go) die gehaltenen Snapshots in private Dateien. Er veröffentlicht dabei kein Backup. Jede Folgerunde liest Quelle und Kandidat vollständig, schreibt die Unterschiede und prüft den ganzen Kandidaten nach dem Flush.

Vor dem Freeze prüft der Runner, ob die I/O-Limits die Live-Runde innerhalb von 30 Minuten überhaupt zulassen. Für den Snapshot-Abbau wartet der Client bis zu eine weitere Minute. In beiden Richtungen prüft srv vor dem Stop die hostweite Transfersperre. Das reserviert sie nicht. Belegt ein anderer Transfer sie danach, warten Schlussrunde und Rückschreibung jeweils höchstens 100 ms auf die Sperre. Der Gast bleibt dann gestoppt. Den Commit mit derselben ID wiederholen.

Der Peer reserviert vor dem Stop die Auftrags-ID. Der Standby bleibt bis zur Entscheidung für eine Notübernahme verfügbar. Der Peer bindet den Auftrag an den bisherigen Standby, die Commit-ID und die endgültige Prüfsumme, bevor die Quelle `committing` speichert. Nur `precopy-release` darf die aktive Reservierung atomar durch die Startsperre für den alten Besitzer ersetzen. Beim Entfernen der Kandidaten prüft der Runner Gerät, Inode und Erstellungszeit. Vor der Rückschreibung und bei jeder Wiederholung müssen Commit-ID und Prüfsumme zum Runner-Journal passen. Fehlt es, verweigert der Runner die Rückschreibung.

Mit explizitem Budget braucht srv die Dauer der ersten Vollrunde. Seit 6.3f.8 kalkuliert Enable mit der frischen Live-Runde und den I/O-Limits für die tatsächlich gelesenen, geschriebenen und zurückgelesenen Daten. Für Disable kalkuliert srv acht vollständige Lesedurchgänge und eine mögliche vollständige Rückschreibung. Fehlen für verwaltete Original-LVs Lese- oder Schreiblimits, bleibt der Gast bei gesetztem Budget aktiv.

**Kosten nach dem Stop:** Der [Rückweg](../../internal/vmrunner/ha_return_copy.go) gleicht den Kandidaten mit dem gestoppten Primary ab. Nach der Entscheidung behält srv dessen Prüfsumme und entfernt die temporären Dateien. Vor dem ersten Schreibzugriff auf die gesperrten lokalen Originale prüft srv den Primary erneut gegen diese Prüfsumme. Dann vergleicht es den Primary mit den Originalen, schreibt abweichende Blöcke und liest das Ergebnis vollständig zurück. `retire` öffnet die lokalen Disks nochmals zur Kontrolle. Kleine Änderungen reduzieren die Schreibmenge, aber die Vollscans bleiben. Die Live-Runden garantieren daher keine kürzere Unterbrechung als die Offline-Rückgabe.

Nur vor der dauerhaften Entscheidung des Peers darf srv zum nachweislich intakten HA-Besitzer zurückkehren. Danach verweigert srv den Abbruch, selbst wenn die Quelle noch `verified` meldet. Den Abbau mit derselben Commit-ID fortsetzen oder beide Seiten gesperrt lassen. Erst nach `retire` die geprüfte lokale Zuordnung als vollständigen Satz mit wiederholbarem Journalwechsel freigeben. Nach lokalem Schreibbeginn sind die stillgelegten Replikate veraltet. Lokalen Start mit Schreibprobe, Stop, frisches Backup und isolierten Restore beider Journale prüfen. `purge` bleibt ein separater, manuell freizugebender Schritt. Kein automatisches Löschen bei Zeitablauf. Bei Verlust der einzigen aktuellen Kopie Backup isoliert wiederherstellen und den tatsächlichen Sicherungszeitpunkt ausweisen.

**Drei-Knoten-Test mit Firecracker und DRBD 9.2.21:** Die VM hatte ein 80-MiB-Rootfs und ein 16-MiB-Datenvolume. Auf A dauerte der erste `sync` einschließlich Einrichtung 17,13 s, `commit` 16,21 s. Nach der Offline-Rückgabe, einem neuen HA-Satz und dem Wechsel auf B dauerte der erste Rückwärts-`sync` 4,70 s, `commit` 16,91 s. Die SSH-Zeiten enthalten die frische Live-Runde vor dem Stop. Sie messen keine externe Ausfallzeit. In beiden Fällen behielt der Gast beim erneuten Commit dieselbe PID. Der isolierte Restore enthielt die bestätigten Schreibproben beider Disks.

#### 6.3f.6: Reihenfolge und Abnahme

1. **Messbasis und Pre-Copy-Pilot:** Offline-Weg instrumentieren, dann auf Wegwerfgeräten Vorabkopie und Schlussrunde in beiden Richtungen messen. Keine Änderung an produktiven `enable`- oder `purge`-Pfaden. Vor der Integration pro Backend festhalten, welche Vollscans nach dem Stopp verbleiben.
2. **Journal und API:** Fähigkeiten, rein lesender Plan, Sperren und Recovery zuerst. Zustandsmodell mit zweifacher Recovery, alten Runnern, vertauschten IDs, parallelem Stop, Start, Backup und Rollback nur einer Datenbank. Ohne fertigen Datenpfad keinen Commit erlauben.
3. **Enable:** Erst Vollrunde und Offline-Rückweg, dann bestätigte Deltas und Budget. Bei Btrfs, Thin, Thick und gemischten VMs Root, angehängte und abgehängte RAW-Daten prüfen. Nullung, Löcher, Änderungen an Diskgrenzen, voller Pool, COW-Überlauf, defekter Index und verlorene letzte Antwort müssen echte Gegenproben haben.
4. **Disable:** Lokale Kandidaten und Rückkehr auf A sowie nach Switch auf B. Abbruch nach jeder Disk, vor und nach Flush, `committing`, Demotion, `down`, Satzwechsel, `retire`, erstem Boot und `purge`. Nach einem Crash zwischen dauerhaftem `committing` und erstem `demote` muss auch die zweite Recovery einen Rücksprung zum HA-Besitzer verweigern. Auch Witness-Ausfall, Netztrennung und Besitzerverlust während jeder Phase prüfen. Nach jedem Fehler höchstens ein schreibberechtigter Satz, keine verlorene bestätigte Transaktion bei erfolgreicher Übergabe, keine Löschung aktiver oder ungeklärter Disks.
5. **Vergleich:** Kleine CI-Fixtures und 8 GiB Thin mit 0, 4 und 256 MiB Änderungen, zusätzlich dauerhafte Schreiblast über der Kopierrate. Auf geeigneter Hardware 100 GiB und 1 TiB mit gleicher Belegung und Last. Je Variante mindestens fünf Läufe, Reihenfolge wechseln. HTTP-Unterbrechung extern, bestätigte Sequenzen, unabhängiger Vollvergleich nach Stilllegung, logische und physische Belegung, Netzwerkbytes, Disk-I/O, Bootzeit und Abbruchgrund protokollieren. Keine Verbesserung durch ausgelassene Prüfungen werten.
6. **Freigabe:** [HA-Matrix](../../test/qemu/ha-matrix.sh), Restore über alle drei Stores, 100 Initialisierungen bei Bootstrap-Änderungen, Go, Vet, Race, Hegel, Mutationen und zwei unabhängige Reviews zu Schreibrecht und Messmethodik. Neue Varianten einzeln abschaltbar halten. Beim Rückzug neue Vorbereitungen sperren, offene Aufträge klären und bestehende HA-Sätze weiter bedienen. Keine automatische Umstellung vorhandener VMs.

**Rückzug und Recovery:** Beide Datenhosts prüfen `SRV_HA_PRECOPY_ADMISSION` vor einem neuen Auftrag. `enable` und `disable` erlauben jeweils nur die genannte Richtung. `none` sperrt beide, ohne den Topologiedigest zu ändern. Nach einem Controller-Neustart laufen geplante Runden nicht von selbst weiter. Für offene Aufträge gilt der [Ablauf zur Wiederaufnahme](../reference/ssh-commands.md#move-a-running-vm-to-or-from-ha-with-pre-copy).

Beim Rückweg binden die Datenknoten die Freigabe an den Auftrag im Namens- und Ressourcenjournal. Ein älterer SQLite-Stand darf diese Entscheidung nicht aufheben. Nach einem unterbrochenen `restore` muss der Runner den Inhalt erneut vergleichen. Bei `demote`, `down` und `retire` bestätigt er eine offene Aktion nur, wenn der tatsächliche Zustand sie belegt. Der Witness prüft beim Abbau, dass Ressource und Konfiguration fehlen. Die lokale Startsperre fällt frühestens nach dem dauerhaften `retired`-Beleg. Alte lokale Disks auf dem früheren Besitzer bleiben gesperrt.

**Messverfahren:** Die [Vergleichsmatrix](../reference/testing.md) misst die HTTP-Lücke außerhalb des Gasts. Vor dem Start hält ein Test-Hook den Zielzustand mit Thin-Snapshots fest. Die Zeit dafür ist in der Lücke enthalten und separat ausgewiesen. Nach dem Boot vergleicht der Test beide Disks byteweise mit der stillgelegten Quelle und prüft die bestätigte Schreibfolge samt Nutzdaten im Gast. Ein abgelehnter Commit liefert keine Ausfallzeit von null. Für einen Median müssen beide Verfahren alle fünf Wiederholungen erfolgreich abschließen. Bei Dauerlast muss außerdem die bestätigte Schreibrate beider Varianten über derselben Vollrundenrate liegen.

**Smoke-Test im verschachtelten Cluster:** Bei 80 MiB Root, 16 MiB Daten und 4 MiB Änderungen dauerte die HTTP-Unterbrechung beim Enable offline 19,10 s und mit Pre-Copy 9,84 s. Beim Disable waren es 7,86 s und 11,17 s. Alle acht Diskvergleiche und die Gastprüfungen bestanden. Das sind Einzelmessungen inklusive 0,24 bis 0,29 s für die Test-Snapshots. Daraus lässt sich keine Empfehlung für größere Disks ableiten.

**Abnahme im verschachtelten Cluster (30.12.2026):** `PASS ha-bench quick 32`. Bei allen acht Enable-Vergleichen verkürzte Pre-Copy die HTTP-Unterbrechung. Bei allen acht Disable-Vergleichen war der Offline-Weg schneller. Alle 64 byteweisen Diskvergleiche und die Prüfungen der bestätigten Schreibfolgen und Nutzdaten bestanden. Die separate HA-Matrix bestand mit 19 Szenarien und sechs Restore-Varianten.

HTTP-Unterbrechung in Sekunden, jeweils eine Messung pro Kombination mit 80 MiB Root und einem Thin-Datenvolume:

| Daten | Änderungen | Enable offline | Enable Pre-Copy | Disable offline | Disable Pre-Copy |
|---|---|---:|---:|---:|---:|
| 384 MiB | 0 MiB | 35,01 | 10,59 | 13,37 | 19,49 |
| 384 MiB | 4 MiB | 33,93 | 13,10 | 13,71 | 19,39 |
| 384 MiB | 256 MiB | 33,09 | 10,71 | 14,17 | 21,82 |
| 384 MiB | Dauerlast | 34,04 | 14,52 | 13,41 | 50,80 |
| 8 GiB | 0 MiB | 344,17 | 35,85 | 136,96 | 209,94 |
| 8 GiB | 4 MiB | 352,41 | 33,18 | 128,83 | 237,91 |
| 8 GiB | 256 MiB | 355,82 | 29,79 | 129,43 | 236,69 |
| 8 GiB | Dauerlast | 754,99 | 60,49 | 128,93 | 244,70 |

**Lastnachweis:** Im ersten 8-GiB-Enable-Versuch erreichte der Gast während der Folgerunde nur 20,68 MiB/s bei 22,37 MiB/s Referenz. Deshalb ersetzt ein neues Messpaar mit 24 MiB/s Schreiblimit auf der Replikationsdisk von B beide Werte. Beim Disable begrenzte QEMU für beide Größen die Btrfs-Disk von A auf 10 MiB/s. Die Limits galten jeweils für beide Verfahren und nur bei Dauerlast. Im neuen Enable-Paar übertrafen 35,13 MiB/s offline und 22,45 MiB/s mit Pre-Copy die gemessene Vollrundenrate von 10,79 MiB/s. Alle vier Lastpaare erfüllten die Durchsatz- und Fortschrittsprüfungen. Der Gast überschrieb wiederholt dieselben 256 MiB. Eine hohe Schreibrate allein erzwingt daher keinen Abbruch wegen fehlender Konvergenz.

**Grenzen:** Die Tabelle zeigt die externe Unterbrechung, nicht die gesamte Laufzeit einschließlich Vorabkopie und Wartezeit. Die gedrosselten Lastfälle lassen sich nur innerhalb des jeweiligen Paars vergleichen. Die 32 Einzelmessungen ersetzen weder die fünf wechselnden Wiederholungen je Variante noch die ausstehenden Hardwaretests mit 100 GiB und 1 TiB. Für eine kurze Unterbrechung spricht dieser Test beim Enable für Pre-Copy und beim Disable für den Offline-Weg.

#### 6.3f.7: Latenz beim HA-Enable

Im verschachtelten Firecracker-Cluster schrieb der Gast 256 MiB auf ein 8-GiB-Thin-Volume. Zusammen mit dem 80-MiB-Rootfs las srv in der letzten Live-Runde 292 MiB und schrieb 284 MiB. Nach dem Stop musste srv in beiden Läufen nur noch 12 MiB kopieren. Die abschließende Prüfung las trotzdem alle 8.272 MiB vom Primary zurück. DRBD übernimmt die Replikation. Der lokale Vergleich mit dem Quellindex erkennt auch falsche Daten, die DRBD korrekt auf beide Seiten geschrieben hat.

| Messpunkt | Vorher | Mit Nullblockvergleich |
|---|---:|---:|
| Letzte Live-Runde | 10,83 s | 9,74 s |
| Stop samt Journal | 0,50 s | 0,59 s |
| Schlussrunde insgesamt | 24,49 s | 20,15 s |
| Davon Zielprüfung einschließlich Zustandskontrollen | 20,81 s | 16,39 s |
| Übernahme und Veröffentlichung | 2,64 s | 2,62 s |
| Externe HTTP-Unterbrechung | 30,15 s | 25,72 s |

Der [Blockvergleich](../../internal/diskhash/diskhash.go) verwendet den bekannten SHA-256-Wert eines 4-MiB-Nullblocks erst, wenn er alle gelesenen Bytes auf Null geprüft hat. Andere Blöcke und kurze Endstücke durchlaufen SHA-256 wie bisher. Die Prüfung spart CPU-Zeit, keine Lesezugriffe. Bei dichter Belegung ist kein entsprechender Gewinn zu erwarten.

Je eine Messung vor und nach der Änderung, keine Hardware-Prognose. Beide Disks stimmten jeweils byteweise überein, der neue Gast bestätigte jeweils alle 64 Schreibvorgänge. Die HTTP-Messung umfasst auch den Test-Snapshot (je 0,28 s) und endet mit der ersten erfolgreichen Antwort, unabhängig vom Ende des Startbefehls. Der [Einzeltest](../reference/testing.md) ist mit `--ha-bench latency` wiederholbar.

#### 6.3f.8: Inkrementelle Schlussprüfung beim Enable

Die erste Runde liest das ganze Ziel zurück. Danach verwendet auch die Schlussrunde den [Kopierer der Live-Runden](../../internal/vmrunner/ha_round_copy.go). Er übernimmt unveränderte Hashes aus dem geprüften Parent. Nach `fsync` und `BLKFLSBUF` liest er jeden geschriebenen Block über den Primary zurück und vergleicht den Digest des gesamten Satzes mit dem Quellindex. Beim erneuten exklusiven Öffnen prüft der Runner Geräteidentität und DRBD-Zustand, ohne alle Daten nochmals zu lesen. Das gilt nur für Pre-Copy-Enable. Offline-Enable und Disable behalten ihre Prüfungen.

**Vertrauensgrenze:** Nur srv verwaltet die Geräte, DRBD repliziert die Schreibvorgänge. Der Runner verlangt denselben Host-Boot, dieselben Geräte und einen unbeschädigten Index der bestätigten Generation. Eine unterbrochene Schreibphase sperrt die Wiederverwendung. Eine unbemerkte Beschädigung eines unveränderten Blocks nach dessen letzter Prüfung kann bis zum Start unerkannt bleiben. Wer nach dem Stopp jedes Byte prüfen muss, verwendet Offline-Enable.

Der Latenztest aus 6.3f.7 lief erneut mit 8 GiB Thin, 80 MiB Rootfs und 256 MiB Gastschreiblast. Die letzte Live-Runde schrieb in beiden Fällen 284 MiB, die Schlussrunde 12 MiB. Der Test verglich danach beide Disks vollständig und fand keine Abweichung. Der neue Gast bestätigte alle 64 Schreibvorgänge.

| Messpunkt | 6.3f.7 | 6.3f.8 |
|---|---:|---:|
| Nach dem Stopp zur Prüfung zurückgelesen | 8.272 MiB | 12 MiB |
| Schlussrunde insgesamt | 20,15 s | 4,05 s |
| Übernahme und Veröffentlichung | 2,62 s | 2,57 s |
| Externe HTTP-Unterbrechung | 25,72 s | 9,56 s |

Je ein Lauf im verschachtelten Firecracker-Cluster. Die Geräte- und DRBD-Kontrollen nach dem Rücklesen dauerten 0,23 s. Die erste vollständige Runde dauerte 345,76 s bei laufendem Gast. Die anschließende Wartezeit von 518,72 s gehört zum Lastprofil des Benchmarks, nicht zur HTTP-Unterbrechung.

#### 6.3f.9: Schlussrunde direkt vom gestoppten LV

Beim Pre-Copy-Enable öffnet der Runner nach bestätigtem Stopp die Original-LVs exklusiv und hält sie bis zum Ende der Rückleseprüfung offen. Damit entfallen Anlage und Abbau eines weiteren LV-Snapshots. Die Live-Runden, Btrfs-Quellen und der Rückweg bleiben unverändert. Für die Replika-Prüfung liest der Runner die LVs gemeinsam mit `lvs` aus und prüft weiterhin jedes Gerät einzeln. Die drei Knoten übernehmen ihre Rollen weiterhin nacheinander.

Nach dem Flush vergleicht `thin_delta` den letzten bestätigten Snapshot mit dem aktiven Thin-Original. Der Runner prüft die Identität des Parents, die vollständige DM-Tabelle und die Pool-Zuordnung. Nach dem Rücklesen muss das Original noch dieselbe Identität haben. Eine abweichende Identität bricht die Runde ab. Bei unbrauchbarem Delta liest srv die ganze Quelle, ebenso bei Thick. Nur veränderte Blöcke gehen an DRBD. Es gelten die Vertrauensgrenzen aus 6.3f.8.

| 8 GiB Thin, 80 MiB Rootfs, 256 MiB Schreiblast | 6.3f.8 | 6.3f.9 |
|---|---:|---:|
| Nach dem Stopp geschrieben und zurückgelesen | 12 MiB | 12 MiB |
| Schlussrunde insgesamt | 4,05 s | 2,60 s |
| Übernahme und Veröffentlichung | 2,57 s | 1,36 s |
| Externe HTTP-Unterbrechung | 9,56 s | 6,50 s |

Je ein [Latenztest](../reference/testing.md) im verschachtelten Cluster. Beide Diskvergleiche waren bytegleich, alle 64 bestätigten Schreibvorgänge blieben erhalten. Von den 2,60 s der neuen Schlussrunde entfielen 760 ms auf die Quellvorbereitung, 362 ms auf die Blockarbeit und 631 ms auf die Freigabe der Vorgängergeneration. Die erste Kopie dauerte 339,11 s bei laufendem Gast. Die HTTP-Probe misst unabhängig von den Befehlslaufzeiten bis zur ersten erfolgreichen Antwort.

### 6.3g: Softwareabnahme der HA-Übergabe

**Nur Labor.** Bei der Rückkehr auf lokale Disks muss der Peer einen abgebrochenen Auftrag auch dann erkennen, wenn die Abbruchantwort verloren ging und SQLite noch die Reservierung enthält. Unter derselben VM-Sperre bestätigt zuerst der Runner die Freigabe für die Commit-ID und die Prüfsumme der Schlussrunde. Erst danach ersetzt der Dienst den Standby-Eintrag. Bei einer Wiederholung prüft der Runner den Beleg erneut. Vor dem Gaststopp müssen beide Dienste dieses Protokoll unterstützen. Offene Aufträge vor dem Upgrade mit der bisherigen Version abschließen.

Nach dem Pre-Copy-Enable vergleicht der Clustertest die abgehängten Thin- und Thick-Volumes beim Offline-Disable und nach dem anschließenden Btrfs-Restore mit den Prüfsummen vom Umschaltzeitpunkt. Der separate Pre-Copy-Disable nach dem Hostwechsel prüft nur Root- und Datenbankdisk. Die HTTP-Messung trennt die größte Lücke während des gesamten Versuchs von der Unterbrechung beim Bootwechsel. Für ältere Messungen ohne Zeitstempel unmittelbar vor der Übergabe fehlt dieser Nachweis.

Bei der [Softwareabnahme](../reference/testing.md#ha-acceptance) initialisierte der Runner 100 von 100 DRBD-Ressourcen und baute jede auf beiden Datenhosts und dem Witness wieder ab. Auch die separaten DRBD-Tests für Pre-Copy, Live-Rejoin und Snapshot-Ausfälle bestanden.

Am 30.12.2026 bestanden alle 19 Clusterfälle und sechs Restore-Varianten mit DRBD 9.2.21, Linux 6.12.122 und Firecracker 1.19.0-dev in QEMU. Nach einem Orb-Neustart und einem Prozessabbruch zählten nur vollständig abgeschlossene Fälle desselben Code- und Teststands. Die vier Übergaben ergaben acht bytegleiche Diskvergleiche. Die größte HTTP-Lücke fiel jeweils mit dem Bootwechsel zusammen. Beim Einschalten sank sie von 16,46 s offline auf 6,29 s mit Pre-Copy. Beim Ausschalten dauerte sie mit Pre-Copy länger (8,67 s statt 6,58 s). Das sind Einzelmessungen.

| Restore bis zur ersten erfolgreichen SQL-Prüfung | Offline | Live, manuell | Live, per Policy |
| --- | ---: | ---: | ---: |
| Verzeichnis | 15,755 s | 12,500 s | 12,445 s |
| SSH | 11,374 s | 12,057 s | 11,964 s |
| S3 | 9,120 s | 12,175 s | 11,975 s |

Go 1.27.1: Tests, Race-Detektor, Vet und privilegierte Prüfungen bestanden. Die zehn Zustandsmodelle liefen mit je 500 Fällen (Seed 20261230). Beim ersten Mutationslauf überschritten acht Fälle das Zeitlimit. Mit `GOTMPDIR=/tmp` erkannte der vollständige zweite Lauf alle 63 Mutationen bei gleichem Zeitlimit.

Die [physische Ausfallübung und der Einzelpilot](../tasks/drbd-ha.md#vom-labor-zum-einzelpilot) bleiben getrennte Entscheidungen. Die Softwaretests belegen weder die Abschaltung eines Hosts noch seine Neustartsperre. Automatische Übernahmen bleiben ausgeschlossen.

### 6.12. Roadmap für LVM und HA

**Zuerst große HA-Backups absichern und den Platzbedarf auf beiden Hosts sichtbar machen.** Ein voller Thin-Pool kann mehrere VMs gleichzeitig treffen. Ein fehlgeschlagenes Backup lässt sich auch mit zwei synchronen Replikaten nicht ersetzen: DRBD repliziert versehentliche Löschungen mit.

Die Phasennummern in der Tabelle bezeichnen Arbeitspakete, die gleich nummerierten Abschnitte weiter oben beschreiben die Architektur. P0 sperrt den ersten betreuten Einsatz, bis der Nachweis für die konkrete VM vorliegt. P1 folgt im Ausbau, P2 braucht eine eigene Entscheidung. 6.4 hat die Laborabnahme bestanden. Als Nächstes folgt 6.6, vor den Volume-Änderungen aus 6.5.

| Priorität | Phase | Was vor dem nächsten Schritt nachzuweisen ist |
| --- | --- | --- |
| P0 | [6.4: HA-Backups](#613-phase-64-ha-backups-mit-begrenztem-lesefenster) | Sicherung und unabhängiger Restore passen auf beiden möglichen Besitzern ins Betriebsfenster. |
| P0 | [6.6: Poolreserven und Alarme](#614-phase-66-poolreserven-und-alarme) | Beide Hosts haben nachweislich Reserve. Der Betrieb erkennt Platzmangel und blockierte Gast-I/O rechtzeitig. |
| P0 | 6.8: Hardware und Einzelpilot | Physische Abschaltung, Neustartsperre, Rejoin und Wiederherstellung auf der Zielhardware belegen. Erst danach über eine einzelne Pilot-VM entscheiden. |
| P1 | 6.5: Volumes ändern | Zuerst vergrößern, dann hinzufügen, abgleichen, abtrennen und entfernen. Poolwechsel zuletzt. Kapazitätsprüfung aus 6.6 verwenden. |
| P1 | 6.7: Konfiguration ändern | Backup-Policy und Hooks auf beiden Hosts gemeinsam umstellen. Danach weitere Einstellungen einzeln zulassen. |
| P2 | 7: Automatische Übernahme | Erst nach ausgewertetem Einzelpilot über Automatisierung entscheiden. Bis dahin bleibt die Übernahme manuell. |

#### P0: Backup und Kapazität unter Last prüfen

- **6.4 – Lesefenster.** Das [Live-Backup](../tasks/offsite-backups.md#live-backups-on-a-drbd-primary) hat ohne lokalen Messwert ab dem Snapshot einschließlich Gastfreigabe 30 Minuten zum Lesen. Für 1 TiB sind das bereits rund 583 MiB/s ohne Reserve. Deduplizierung spart Uploads, aber keinen vollständigen Quellscan. Das größenabhängige Zeitlimit aus 6.4.2 gegen den Platzbedarf bei hoher Schreibrate testen. Bei Zeitüberschreitung Gastfreigabe und Abbau nachweisen, keine unvollständige Generation veröffentlichen.
- **6.4 – Folgesicherungen.** Die Blockindizes und Verifikation aus Phase 5 wiederverwenden. Für Thin zuerst nachweisen, dass `thin_delta` zwei unveränderliche Schnitte derselben Disk vergleichen kann. Referenz an Ressource, Generation, Besitzer und LV-Identität binden. Nach Wechsel, Resync oder unklarer Herkunft vollständig lesen. Für Thick den Vollscan einplanen. Gelesene und übertragene Bytes getrennt messen. Kleine Änderungen, Discards, verlorene Referenzen und abgehängte Disks vor und nach Hostwechsel über Verzeichnis, SSH und S3 bis zur SQL-Probe wiederherstellen. Für kleine VMs reicht vorerst ein nachgewiesener Vollscan im Zeitfenster.
- **6.6 – Poolreserve.** Die [LVM-Prüfungen](../tasks/volumes.md) für lokale und replizierte Disks um eine gemeinsame Sicht auf freie VG-Extents, Thin-Daten und Thin-Metadaten ergänzen. Originale, gehaltene Referenzen, Snapshot-Schreiblast, Rückkopie und Resync einrechnen. Für HA auf beiden Seiten vollständige Belegung einplanen. Thin-Zeroing prüfen. Bei Thick Platz für den Snapshot im VG lassen. Getrennte Pools für kritische und überbuchte Gäste vorsehen.
- **6.6 – Alarmprobe.** 70 % als Warnung und 85 % als kritische Schwelle für Daten und Metadaten getrennt erproben. Die heutige 90-%-Sperre für neue lokale Thin-Aufnahmen schützt laufende Gäste nicht. Auch schnell schrumpfende absolute Reserven melden. Daten und Metadaten getrennt unter Druck setzen, Alarmzustellung und Entwarnung prüfen. Optionale LVM-Erweiterung mit und ohne freie Extents testen. Sie darf keine Voraussetzung für einen sicheren Betrieb sein.

#### P0: Einen laufenden Prozess von einer verfügbaren VM unterscheiden

**6.8:** Die [Ausfallübung](../tasks/drbd-ha.md#vom-labor-zum-einzelpilot) auf freigegebener Hardware in beiden Richtungen ausführen. Vorher ein unabhängiges Verfahren für den vollständigen Diskvergleich festlegen. Für die drei häufig verwechselten Zustände gelten unterschiedliche Erwartungen:

| Störung | Erwartung und Nachweis |
| --- | --- |
| Diskloser Witness fehlt | Bei zwei verbundenen aktuellen Replikaten können Schreibvorgänge weiterlaufen. Normaler Neustart und Live-Backup bleiben gesperrt. Mit einer separaten Test-VM prüfen. Der Witness enthält keine Datenkopie. |
| Datenlink unterbrochen | Der Primary kann mit Quorum allein weiterschreiben. Bestätigte Transaktionen extern protokollieren. Eine veraltete Kopie darf auch bei lokalem `UpToDate` nicht übernehmen. |
| Quorum oder Datenzugriff fehlt | `suspend-io` kann den Gast trotz laufendem Firecracker blockieren. Externe Schreibprobe, DRBD-Zustand und [Alarme](../tasks/prometheus.md) gemeinsam prüfen. Ein Timeout erlaubt keinen Start auf dem Peer. |

Protocol C mit lokalen LVs unter identischer Datenbanklast vergleichen. Auf beiden Hosts `fsync`-Latenz (p95/p99), Durchsatz und Resync-Dauer messen. Langsameren Peer, Netzlatenz und begrenzte Resync-Bandbreite einbeziehen. Für Pre-Copy die externe HTTP-Lücke in beiden Richtungen messen: Der Gast bootet neu, das Budget ist eine Schätzung. Den Pre-Copy-Disable nach Hostwechsel um abgehängte Thin- und Thick-Volumes mit unabhängigem Referenzhash ergänzen. Vor dem Pilot Grenzwerte pro Anwendung festlegen und das Ergebnis mit zwei unabhängigen Reviews prüfen.

#### P1: Änderungen ohne vollständigen HA-Rückbau ermöglichen

**6.5:** Bis zur Freigabe einzelner Operationen gilt der [kontrollierte Rückbau](../tasks/drbd-ha.md#aufnahme-geplanter-wechsel-und-rückbau): `disable`, lokale Daten und Restore prüfen, `purge` vor Größenänderung oder Löschen, danach ändern und neu aufnehmen. Alte Originale nie direkt starten. Zuerst Änderungen mit gestopptem Gast planen. Nach jedem Teilschritt einen Hostausfall und Antwortverlust erzwingen. Beide Hosts müssen dieselben Disk-IDs, Größen, Reihenfolge und Generation bestätigen, bevor srv einen Start erlaubt. Nach dem Vergrößern auch das Dateisystem im Gast prüfen.

**6.7:** Heute müssen Policy, Store-UUID und gegebenenfalls der `--ha-v1`-Freeze-Hook vor `enable` zusammenpassen. Während Pre-Copy sind Backups gesperrt. Eine neue Konfiguration erst nach Bestätigung beider Hosts aktivieren. Bei Abbruch muss die letzte bestätigte Version gelten oder der Auftrag gesperrt bleiben. Einen geplanten Slot über den Besitzerwechsel hinweg genau einmal veröffentlichen und isoliert wiederherstellen.

**Bewusste Grenzen:** Btrfs bleibt als Host-Datenwurzel und für platzsparende Orb-Klone erhalten. Verwaltete LVs gehen direkt an Firecracker. Physische RAW-Geräte, ausgeschlossene Disks, lokale Integrationen und Wazuh-Bindungen bleiben von HA ausgeschlossen. Für HA gelten fester RAM, keine RAM-Snapshots, keine lokalen VM-Backups während der Bindung und kein automatischer Neustart. Jede Lockerung erfordert einen eigenen Nachweis für beide Hosts und den Rückweg.

#### P2: Automatisierung erst nach dem Einzelpilot entscheiden

**Phase 7:** Zuerst Entscheidungen parallel zum manuellen Betrieb protokollieren, ohne Hosts abzuschalten oder Gäste zu starten. Eine Übernahme braucht weiterhin unabhängiges Fencing mit bestätigter Neustartsperre, eindeutigen Besitz, Quorum und aktuelle Daten. Bei fehlender Historie, unerreichbarem Management, verlorener Abschaltantwort oder Ausfall während des Resyncs muss die Automatik anhalten. Keine automatische Rückschaltung. Ein aktiver Betrieb braucht eine eigene Freigabe.

### 6.13. Phase 6.4: HA-Backups mit begrenztem Lesefenster

**6.4.1 bis 6.4.6 im Labor umgesetzt. Die Hardwareabnahme steht aus.** Thin liest bei einer passenden lokalen Referenz nur geänderte Prüfblöcke. Nach einem Besitzerwechsel und auf Thick muss ein Vollscan ins Lesefenster passen. Jede veröffentlichte Generation bleibt ohne Quellhost, lokale Snapshots oder ältere Manifeste wiederherstellbar.

Die Änderung betrifft manuelle und geplante Live-Offsite-Backups auf dem gesunden Primary. Der bestehende `--ha-v1`-Hook, die SSH-Befehle, Verzeichnis, SSH und S3 bleiben erhalten. Gestoppte HA-VMs verwenden weiterhin den vollständigen DRBD-Lesepfad. Die private Rückkopie von `ha disable`, normale VM-Backups und die DRBD-Topologie ändern sich nicht. Weder ein Backup noch eine Referenz erteilt ein Startrecht.

#### 6.4.1: Ausgangswerte und Machbarkeit vor dem Umbau

Zu Beginn des Piloten entfernte der Runner sämtliche Snapshots und lehnte zusätzliche LV-Nachkommen ab. [CreateFullSeries](../../internal/offsite/store.go) erzwang für Live-Aufnahmen `Incremental=false`. [CaptureHA](../../internal/vmrunner/ha_capture.go) erwartete exakt die Summe aller Gastdiskgrößen. Ein anderer Writer allein hätte daher keine Quellzugriffe gespart.

1. In der bestehenden [QEMU-Abnahme](../reference/testing.md#ha-acceptance) pro Disk logische Bytes, tatsächlich gelesene Snapshot-Bytes, Stream-Bytes und neu hochgeladene Nutzdaten getrennt erfassen. Dazu Gastpause, Zeit vom Schnitt bis zum letzten Byte, Abbau, Manifestbestätigung, niedrigste Poolreserve und externe SQL-Latenz messen. Dieselbe Last mit und ohne Backup vergleichen. Keine VM- oder Auftrags-IDs als Prometheus-Labels.
2. Auf einem Wegwerf-Primary zwei schreibgeschützte Thin-Snapshots desselben Replikat-LVs unter fortlaufenden Gastschreibvorgängen vergleichen. Nur den ersten nach dem Lesen inaktiv halten. Prüfen, wie LVM beide Nachkommen, UUIDs, Thin-IDs, Tags und Mapper vor und nach Runner-Neustart meldet. `thin_delta` nach bestätigter Gastfreigabe ausführen. Die aus erster Kopie und Änderungen rekonstruierte Gastdisk byteweise mit dem zweiten Schnitt vergleichen.
3. Metadatenänderungen außerhalb der Gastdisk, einen grenzüberschreitenden letzten Chunk, Discards mit unveränderten Nachbarbytes und einen leeren Unterschied erzwingen. Unter Platzdruck die Referenz entfernen und anschließend Start, Switch, Rejoin und `disable` prüfen. Einen fremden Snapshot als Negativkontrolle stehen lassen: srv muss ihn ablehnen und unangetastet lassen.

**Messung im HA-Cluster.** Bei drei Live-Backups ins Verzeichnis las und streamte srv jeweils 120 MiB (80 MiB Root, 24 MiB Archiv, 16 MiB Datenbank). Beim Wechsel auf B speicherte der Store nur 512.608 Byte neue komprimierte Chunks. Der Restore bis zur SQL-Probe dauerte 12,53 s. Die kleinsten beobachteten Reserven betrugen 4.840 Daten- und 896 Metadatenblöcke. Zwischen zwei Messungen lagen mindestens 100 ms.

| Primary | Freeze (ms) | Letztes Runner-Byte ab Schnitt (ms) | Abbaudauer (ms) | Freigabe ab Schnitt (ms) | Manifest ab Schnitt (ms) | Neue Chunks (Byte) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| A | 1.216 | 1.565 | 862 | 2.891 | 3.227 | 7.868.133 |
| B | 1.368 | 1.871 | 686 | 3.086 | 3.435 | 512.608 |
| A | 1.130 | 1.395 | 1.299 | 3.164 | 3.517 | 28.427 |

**Separater Thin-Pilot mit DRBD 9.2.21.** `drbd-vm --snapshot-load delta` sicherte jeden Schnitt zuerst vollständig und danach in einen zweiten, unabhängigen Store. Alle fünf Wiederherstellungen booteten mit der extern bestätigten Sequenz und dem passenden Token. Alle 15 Gastdisks stimmten byteweise mit dem jeweiligen Schnitt überein. Der Vollscan las pro Schnitt 234.758.144 Byte über alle drei Disks, davon 33.513.472 Byte im abgehängten Archiv. Die Tabelle zeigt die vom Writer angeforderten und gestreamten Bytes, ohne Prüflesungen und Kernel-Readahead.

| Archivänderung | Delta Archiv (Byte) | Delta alle Disks (Byte) | Lesefenster Vollscan / Delta (ms) |
| --- | ---: | ---: | ---: |
| Erstkopie | 33.513.472 | 234.758.144 | 2.881 / 1.025 |
| Keine | 0 | 37.748.736 | 2.104 / 411 |
| 4 MiB geschrieben | 8.347.648 | 41.902.080 | 1.887 / 819 |
| 1 MiB Discard | 4.194.304 | 37.748.736 | 2.076 / 719 |
| Gastende | 4.153.344 | 37.707.776 | 2.098 / 683 |

Beim 4-MiB-Schreibtest änderte DRBD auch den letzten Thin-Chunk. Von dessen 64 KiB gehören 24 KiB dem Gast und 40 KiB den Metadaten. Der Writer liest deshalb zusätzlich den am Gastende gekürzten Prüfblock. Änderungen vollständig jenseits des Gastendes erzeugten auf einer isolierten Kopie keinen Gastbereich. Beim Discard blieben beide Nachbarn erhalten.

Der zweite Store profitierte vom warmen Cache, wie schon die gleich große Erstkopie zeigt. Die Zeiten belegen keine Beschleunigung auf Hardware. Ohne Backup betrug der externe p95-Abstand zwischen SQL-Bestätigungen 119,51 ms, in der gesamten Versuchsreihe einschließlich Prüfungen und Restore-Boots 145,01 ms. Von 499 Bestätigungen lag keine Lücke über 859,62 ms. Der Durchsatz sank von 10,53 auf 9,33 Transaktionen/s.

**Entscheidung:** Nach 6.4.2 mit der Referenzverwaltung in 6.4.3 fortfahren. Im Cluster behielten der aktive, schreibgeschützte Schnitt und die inaktive Referenz ihre Identität über den Runner-Neustart. Nach Entfernen der Referenz unter Platzdruck lehnte srv einen fremden Snapshot mit wiederverwendeter Thin-ID und anderer UUID ab und ließ ihn bestehen. Start, Wechsel, Rejoin und Rückbau gelangen nach Bereinigung der Test-LVs. Die produktive Nachkommenprüfung bleibt strikt. DRBD-Resync-Bitmaps belegen keine Änderungen seit einem bestimmten Backup.

#### 6.4.2: Das Lesefenster vom Freeze trennen

Der [Provisioner](../../internal/provision/ha_offsite.go) fragt vor der Reservierung die Runner-Fähigkeit `Srv-HA-Read-Window: 1` ab. Der [Runner](../../internal/vmrunner/ha_capture.go) prüft die Prognose vor dem Freeze und setzt beim Schnitt die absolute Frist `ReadUntil`. Diese Frist gilt im Journal, im Stream, beim Client und beim Abbruch eines blockierten Store-Uploads. Wiederholungen, Fortschritt und Dienstneustart verlängern sie nicht. Nur eine gültige v1-Antwort ohne Header erlaubt den alten Vollscan mit 30 Minuten. Nach unklarer Antwort startet srv keinen zweiten Versuch.

- Für die Zulassung alle Gastgrößen einschließlich abgehängter Volumes addieren. Reserve für die tatsächlichen Backing-LVs, Snapshot-Schreiblast und Thin-Metadaten separat prüfen. Bei hartem Leselimit die Mindestdauer des Vollscans berechnen. Für den Zielstore den langsameren Wert aus gemessenem End-to-End-Durchsatz und wirksamer Drossel verwenden. Ein Netzlimit betrifft nur entfernte Ziele. Unbegrenzte oder unbekannte Raten sind kein Durchsatznachweis.
- **Versuchswerte:** 30 Minuten Mindestfenster, 25 % Zeitreserve, zwei Stunden harte Obergrenze. Auf volle Minuten aufrunden. Beispiel: 1 TiB bei 256 MiB/s braucht 4.096 Sekunden, mit Reserve 5.120 Sekunden, also 86 Minuten. Bei 128 MiB/s wären es 171 Minuten: vor dem Freeze ablehnen und benötigte Rate melden. Ohne belastbare Messung zunächst beim bisherigen Fenster bleiben und die fehlende Prognose ausweisen. Ein bekanntes Limit, das den Vollscan darin ausschließt, sperrt die Aufnahme. Vor Festlegung der Standardwerte die Messreihe aus 6.4.6 auswerten.
- Das Gastfenster von zwölf Sekunden, sofortiges Thaw auch bei Verbindungsabbruch, die laufende Besitzer-, Quorum- und Platzprüfung sowie die separate Minute für den Abbau bleiben bestehen. Auch die Fortschrittsgrenzen für einzelne I/O-Vorgänge bleiben bestehen. `HAStreamTimeout` für die private Pre-Copy-Rückgabe nicht global erhöhen. Abbruch bei fehlender Reserve unabhängig von der Restzeit. Keine erzwungene LV-Löschung bei festhängendem Kernel-I/O.

**Messwert:** Nach einem bestätigten Vollscan von mindestens einer Sekunde speichert srv sieben Tage lang den letzten Durchsatz je Host, Pool, Store-UUID und Zielart (lokal oder entfernt). Dafür teilt srv die logischen Gastbytes ohne Dumps durch die Zeit vom Schnitt bis zur bestätigten Veröffentlichung. Ein abgebrochener Upload oder ein bereits veröffentlichter Slot liefert keinen neuen Wert. Bei einem großen Erstscan kann deshalb zuerst eine kleinere VM am selben Pool und Ziel nötig sein.

**Abnahme:** Im Firecracker-Cluster meldeten A und nach dem Wechsel B zunächst keinen Messwert. Auf A dauerte der erste Scan von 120 MiB bis zur bestätigten Veröffentlichung 6,218 Sekunden. Nach dem Neustart nutzte A die daraus berechneten 20.236.081 B/s. Alle drei kleinen Sicherungen blieben bei 30 Minuten. Die Wiederherstellung bis zur SQL-Abfrage dauerte 13,106 Sekunden.

Go-Tests prüfen die verlängerte Frist mit kontrollierter Uhr, die Grenze von zwei Stunden bis auf einen Sektor und blockierte Uploads für Verzeichnis, SSH und S3. Schlägt der Schnitt nach dem Freeze fehl, muss der Client das erfolgreiche Auftauen trotzdem bestätigen. Der Regressionstest prüft, dass der Runner danach Journal und Pool-Sperre entfernt, ohne einen Datenstrom zu starten.

#### 6.4.3: Eine begrenzte Referenz pro Thin-Disk verwalten

Pro Ressource und Disk bleibt höchstens ein inaktiver, schreibgeschützter Referenz-Snapshot auf dem aktuellen Primary. Während der Aufnahme darf genau der neue Schnitt hinzukommen. Verschiedene Stores teilen dieses Platzlimit: Passt die letzte Referenz nicht zum Zielstore, liest srv vollständig. Damit können wechselnde Ziele mehr Vollscans auslösen, aber keine unbeschränkte Zahl lokaler Snapshots erzeugen. Thick behält keine Referenz.

Der Runner führt den Referenzbeleg im Ressourcenverzeichnis getrennt vom laufenden `backup-v1.json`. Er nutzt die vorhandenen [Thin-Identitätsprüfungen](../../internal/vmrunner/block_snapshot_refs.go) und die Poolreservierung. Der Beleg bindet Ressource, HA-Generation, Besitzer und Boot-ID, Disk-ID, Gastgröße, VG-, Pool-, Origin- und Snapshot-UUID, Thin-ID und Tags an Store-UUID, Serie, Manifest-ID und Indexprüfsumme. Ein Pfad oder eine wiederverwendete Thin-ID allein reicht nie. Nur srv verwaltet diese LVs.

Das Monitoring liest die Referenzen aller Ressourcen mit einem gemeinsamen LVM-Bericht und einer Abfrage der Device-Mapper-Zuordnungen. Dafür gelten insgesamt höchstens zwei Sekunden. Ist die Registry gesperrt oder fehlt ein Bericht, meldet der Dienst `inventory_unavailable`. Nur ein nachgewiesener Konflikt erfordert eine Bereinigung. Vor Änderungen prüft der Runner die betroffenen LVs erneut einzeln.

| Zeitpunkt | Zulässiger Zustand und Aktion |
| --- | --- |
| Vor der Aufnahme | HA-Generation und laufenden Besitzer prüfen. Unter Ressourcen- und Poolsperre Inventar mit Beleg abgleichen. Eine Probe oder veraltete Anfrage darf keine Referenz entfernen. Bei unbekannten Nachkommen, Schreibzugriff oder unklarer Identität sperren. |
| Während der Aufnahme | Nur die belegte Referenz und den aktuellen Schnitt zulassen. Beide gegen die Reserve rechnen. Die alte Referenz erst freigeben, wenn die vollständige Bereichsliste vorliegt und die Metadatenreservierung nachweislich gelöst ist. |
| Nach dem Stream | Handles schließen. Neuen Schnitt entweder kontrolliert löschen oder als inaktiven Kandidaten dauerhaft belegen. Erst nach geprüftem Inventar und Freigabe der aktiven Aufnahmesperre `released` melden. Ein Kandidat ist noch keine nutzbare Basis. |
| Nach Veröffentlichung | Nur den exakt passenden Kandidaten nach bestätigtem Manifest und Index als Referenz markieren. Bei verlorener Bestätigung darf die nächste Aufnahme vollständig lesen. Ein publiziertes Backup bleibt auch ohne Referenz gültig. |
| Vor Besitzerwechsel oder Abbau | Vor geplantem Switch, Disable, Rejoin und Purge belegte Referenzen kontrolliert entfernen. Nach Takeover auf dem neuen Besitzer vollständig lesen. Der ausgefallene Host darf dafür nicht erreichbar sein müssen. Seine Referenzen erst beim isolierten Rejoin bereinigen. |

**Warum 6.4.3 noch vollständig las:** DRBD 9.2.21 liefert in `drbd_nl.c` den Umfang des Resyncs nur bei verbleibender Arbeit. In `drbd_state.c` setzt eine neue Aushandlung den Zähler zurück. Zwei Abfragen mit `events2 --now` können deshalb einen abgeschlossenen Resync übersehen. 6.4.4 vergleicht stattdessen die lokalen Thin-Mappings.

Die [Referenzverwaltung](../../internal/vmrunner/ha_reference.go) speichert `backup-reference-v1.json` nur bei aktiviertem Tracking und wenn alle Gastdisks in den inkrementellen Index passen. Nach der Veröffentlichung bestätigt der Dienst die Indexprüfsummen in Diskreihenfolge außerhalb der Store-Sperre. Ohne Bestätigung bleibt nur ein Kandidat. Die [Recovery](../../internal/vmrunner/ha_backup_recovery.go) prüft auch bei einem Absturz zwischen Kandidat und Freigabe beide Belege. Sie setzt keinen Stream fort. Vor der ersten Löschung markiert der Runner den Beleg mit `Removing`. Erst dann darf bei einem Wiederanlauf ein bereits entferntes LV fehlen. Fremde Nachkommen und veränderte Tags sperren den Vorgang.

**Abnahme im Firecracker-Cluster:** Fünf geplante Sicherungen im Verzeichnis-Store lasen jeweils 120 MiB. Die ersten beiden Thin-Sicherungen auf B schrieben 512.576 und 28.264 neue Nutzbytes in den Store. Die Ersparnis stammt aus der Deduplizierung. Der Runner prüfte drei inaktive Referenzen nach Neustart, blockierte einen fremden Snapshot und einen zusätzlichen Tag und ersetzte den Satz beim nächsten Schnitt. Nach Switch und isoliertem Rejoin blieben keine Referenzen zurück. Der isolierte Importer prüfte die ersten vier Sicherungen und startete die fünfte nach dem Vergleich aller drei Disks. Bis zur SQL-Abfrage vergingen 13,003 Sekunden.

#### 6.4.4: Nur geänderte Gastbereiche übertragen

Der [Store](../../internal/offsite/store.go) stellt über `CreateHASeries` die Manifest-ID, `SaveDisk` und optional den vorhandenen [DeltaWriter](../../internal/offsite/delta.go) bereit. Store-Identität, Policy-Prüfung, Slot-Wiederholung und `LivePublication` bleiben an derselben Stelle. Der Restore verwendet weiterhin die vollständigen Indizes jeder Generation.

Der Runner meldet `Srv-HA-Capture: 2` vor der Reservierung. Ohne diese Fähigkeit bleibt der v1-Bytestrom erhalten. Für v2 bindet der [Runner](../../internal/vmrunner/ha_reference_delta.go) den Vorgänger an denselben laufenden Gast, die HA-Bindung, Serie, Store- und Manifest-ID und alle Indexprüfsummen. Passt eine Disk nicht in den Delta-Index, liest srv den ganzen Satz vollständig. Nur so bleiben die lokalen Referenzen ein zusammengehöriger Satz.

Auch Resync-Schreibvorgänge und Discards gehen in DRBD 9.2.21 über das lokale Backing-Gerät (`drbd_receiver.c`). Solange beide schreibgeschützten Thin-Snapshots nachweislich zum selben Origin gehören, erfasst der Mapping-Vergleich damit auch diese Änderungen. Nach dem Thaw prüft srv beide Sätze, vergleicht die Mappings und entfernt den Vorgänger vor dem Upload. Der Monitor läuft währenddessen weiter. Erst die bestätigte Veröffentlichung macht den neuen Schnitt als Vorgänger nutzbar. Eine Delta-Sicherung erneuert weder die Durchsatzmessung noch das Alter der übernommenen Blöcke.

1. Unter Store-Sperre zuerst einen bereits veröffentlichten Slot erkennen. Sonst vor dem Freeze den neuesten Index der Serie prüfen und nur passende Kandidaten anbieten. Store- und Pool-Schalter respektieren. Bei fehlender oder älterer Basis, nach spätestens 168 Stunden seit dem letzten Volllesen oder bei nicht passendem Index vollständig lesen. Das Alter am tatsächlichen Schnitt erneut prüfen. Ein Delta setzt `FullReadAt` nicht zurück.
2. Das neue Runner-Protokoll ausdrücklich versionieren. Den bisherigen v1-Bytestrom unverändert lassen. Job, Manifest, Nonce, Schnittzeit und Frist binden. Nach `thawed` pro Disk in der vereinbarten Reihenfolge ID, Gastgröße, Modus und gegebenenfalls Parent-ID senden. Danach geordnete Bereiche mit Offset, Länge und exakt diesen Bytes, gefolgt von einem eindeutigen Diskende. Abschließend `released` und EOF verlangen. Keine Zugangsdaten oder Store-Pfade an den Runner senden.
3. [thinPool.delta](../../internal/vmrunner/block_snapshot_delta.go) auf die volle Backing-Größe anwenden. Danach Bereiche auf die Gastgröße beschneiden, reine DRBD-Metadaten verwerfen, mit `offsiteRanges` auf 4-MiB-Prüfblöcke erweitern und zusammenführen. Auch bei `left_only` den aktuellen Block aus dem unveränderlichen Snapshot lesen. Nie den ganzen Block aufgrund eines einzelnen Discards nullen. Bestehende 1-MiB-Chunks und die 256-MiB-Indexgrenze beibehalten.
4. `DeltaWriter.Begin` auch für die erste geeignete Thin-Vollsicherung verwenden, damit der Folgeindex vorliegt. Unveränderte Bereiche ausschließlich aus dem bestätigten Parent übernehmen. Ein leeres Delta braucht einen erfolgreichen Vergleich und einen vollständigen Abschluss. Thick und Disks außerhalb der Delta-Grenze über `SaveDisk` lesen. Bei Überschreitung auch der Vollindexgrenze sowie für Dumps bleibt der Parts-Writer erhalten.
5. Vor der Moduswahl ist ein Vollscan desselben Schnitts erlaubt, wenn Zeit und Reserve reichen. Nach `Begin` führen ein veränderter Index, falsche ID, überlappende Bereiche, fehlende Bytes, zusätzliche Daten oder ein abgebrochener Vergleich zum Abbruch der gesamten Generation. Kein stiller Wechsel des Formats und kein zweiter Freeze im selben Versuch.

**Kapazität vor dem Freeze:** Im Test belegen die drei Replikate logisch 180 MiB. Zusammen mit der Referenz (180 MiB) und der Reserve für den neuen Schnitt (240 MiB) braucht der Runner 600 MiB freie Zusagen zuzüglich Betriebspuffer. Der Testpool auf B hat deshalb 896 MiB. Reicht die Reserve mit Referenz nicht, darf der Runner vor dem Freeze den eindeutig belegten Vorgänger entfernen. Er prüft danach die vollständige Reserve erneut. Bei unklarem Inventar bleibt die Aufnahme gesperrt.

**Messung im Firecracker-Cluster mit Verzeichnis-Store:** Auf B las die erste Thin-Sicherung 120 MiB. Nach Gastschreibzugriffen zählten der Snapshot-Reader und der Stream unabhängig voneinander 16 MiB Root, 8 MiB Datenbank und 0 Byte Archiv. Der Store schrieb 426.242 neue Nutzbytes. Vom Schnitt bis zur Bestätigung dauerte das Delta 6,32 s gegenüber 4,23 s für die Basis. Bei dieser kleinen VM spart der Vergleich 80 % der gelesenen Gastbytes, aber keine Zeit. Nach dem Besitzerwechsel las srv wieder 120 MiB. Nach Ablauf der Basis und Vacuum verglich der isolierte Importer alle drei Disks beider Sicherungen mit ihren jeweiligen Schnitten. Vom Restore-Aufruf bis zur SQL-Probe brauchte das Delta 12,143 s und die fünfte Sicherung (Vollscan) 12,176 s.

#### 6.4.5: Veröffentlichung, Wiederanlauf und Rückweg

Der Dienst hält die VM-Sperre vor der Store-Sperre. Keine erneute VM-Sperre im Store-Callback, kein Store-Zugriff unter dem globalen LV-Register. Den Metadaten-Snapshot nur für `thin_delta` halten, nie über einen Upload. Den bestehenden Snapshot-Monitor auch während Vergleich und leerem Delta ausführen.

| Fehler | Erwartetes Ergebnis |
| --- | --- |
| Freeze, Schnitt oder Thaw unbestätigt | Bestehende Gastfreigabe und Recovery anwenden. Keine Veröffentlichung, kein neuer Parent. Eine abgelaufene Frist beweist kein Thaw. |
| Schreibstau, Quorumverlust, geänderter Besitzer oder voller Pool | Stream abbrechen, Leser beenden und nur belegte Snapshots abbauen. Unklaren Abbau sichtbar sperren. Letzte bestätigte Sicherung bleibt lesbar. |
| Manifest noch nicht geschrieben | Nach `released` alle Objekte auf Vorhandensein prüfen, Besitzer und Policy erneut bestätigen und den Publikationsbeleg vor dem Manifest dauerhaft speichern. Ohne diese Nachweise nicht veröffentlichen. |
| Manifestantwort verloren | Nach SSH-Abbruch unter neuer Sperre das exakte Manifest, die dauerhafte Speicherung und alle referenzierten Objekte erneut prüfen. Kein zweites PUT. Bei offenem Ergebnis behält srv `ha-publish-*` und sperrt die Serie für dieses Ziel. Die [Publikationsprüfung](../../internal/offsite/publication.go) unterscheidet beim Wiederanlauf Treffer und bestätigte Abwesenheit. Ein fehlender Index oder Chunk bleibt ein Fehler. |
| Manifest bestätigt, lokaler Beleg fehlt | Den Slot nicht erneut aufnehmen. Nur bei exakt nachgewiesener Zuordnung die Referenz bestätigen, sonst beim nächsten Mal vollständig lesen. Retention und Restore dürfen von keiner lokalen Referenz abhängen. |

**Wiederanlauf:** Das Journal enthält die erwartete Manifest-Prüfsumme. Erst der Abgleich mit dem Store zeigt, ob die Veröffentlichung gelang. Der Runner verwirft einen unbestätigten Kandidaten vor dem nächsten Schnitt. Bei einem bereits belegten Slot prüft srv die Sicherung im Store, ohne den Gast erneut einzufrieren. Nur der ursprüngliche Auftrag kann nach bestätigter Veröffentlichung und Freigabe der Store-Sperre seine Indexprüfsummen beim Runner hinterlegen.

**Einführung und Rückweg:** Die [Betriebsanleitung](../tasks/drbd-ha.md#live-backups-im-labor-einführen-und-zurücknehmen) trennt die Rückkehr zu Vollscans vom Abschalten der Live-Sicherung. Im Verzeichnis-Test lief derselbe Firecracker-Prozess weiter. Nach `incremental: false` blieb der Delta-Slot ohne weiteren Hook-Aufruf erhalten. Der nächste Slot las 120 statt 24 MiB und hinterließ keine Referenz-LVs. Nach Retention und Vacuum stimmten alle drei wiederhergestellten Disks mit dem Vollschnitt überein. Der isolierte Restore erreichte SQL nach 12,349 s.

**SSH-Ausfälle im Firecracker-Cluster:** Nach verlorener Bestätigung eines Thin-Deltas fand srv beim Neustart das veröffentlichte Manifest. Der Slot blieb einmalig, die lokale Referenz unbestätigt. Der nächste Slot las alle 120 MiB als neue Basis. In einem separaten Versuch verlor der Primary bei blockiertem Upload auf allen drei Disks das Quorum. Der Runner räumte den Schnitt noch während der Blockade ab. Es erschien kein neues Manifest. Nach Wiederverbindung blieben die bestätigten Gastdaten erhalten.

#### 6.4.6: Messreihe und Freigabekriterien

Der [Labortest](../reference/testing.md) trennt die Lastmessung von den Ausfalltests in `ha-restore` und `ha-cluster`. Zwei lokale Stores lesen denselben unveränderlichen Thin-Schnitt. Der Kontrolllauf liest zuerst alle Disks und prüft den Restore. Erst danach startet die inkrementelle Sicherung. Die Zeiten stammen aus dem jeweiligen `PILOT`-Lauf für alle drei Disks, ohne Restore. Sie vergleichen keine kalten Caches und messen keine Gastunterbrechung.

| Änderung am 8-GiB-Archiv | Archiv gelesen (Thin, inkrementeller Store) | Neue Archiv-Chunks in Byte | Vollscan / inkrementeller Store in s |
| --- | ---: | ---: | ---: |
| Erstaufnahme | 8 GiB | 132 | 50,87 / 32,40 |
| Keine | 0 | 0 | 49,77 / 0,99 |
| 4 MiB ausgerichtet | 4 MiB | 4.194.452 | 87,65 / 0,85 |
| 1 MiB Discard | 4 MiB | 0 | 57,63 / 0,94 |
| 256 MiB | 256 MiB | 268.444.928 | 50,06 / 3,60 |
| 8 × 4 KiB verteilt | 32 MiB | 34.048 | 46,88 / 1,07 |
| Komplett überschrieben | 8 GiB | 8.590.237.696 | 136,25 / 103,11 |

Die laufende VM verursachte bei jedem Folgelauf zusätzlich 24 MiB Root- und 12 MiB DB-Lesezugriffe. Beide Stores legten pro Schnitt gleich viele neue Chunk-Bytes ab. Das Delta spart hier Quell-I/O. Der vollständige Kontrolllauf las drei Indizes (335.672 Byte), der Delta-Folgelauf neun (1.208.232 Byte). Beide schrieben jeweils drei Indizes (335.672 bzw. 402.744 Byte). Die drei Mapping-Vergleiche dauerten zusammen 446 bis 686 ms. Bei unverändertem Archiv zählte das Thin-Metadatengerät während des Deltas 143.360 gelesene und 110.592 geschriebene Byte einschließlich Gastaktivität. Die sieben Thin-Schnitte ergaben 42 bytegenaue Diskvergleiche und sieben Restore-Boots. Das Freeze-Fenster lag im Median bei 758 ms, das Maximum bei 1.131 ms.

Thick las siebenmal das ganze Archiv. Die Vollscans dauerten 47,69 bis 99,29 s, das Freeze-Fenster im Median 521 ms und maximal 724 ms. Weitere 21 Diskvergleiche und sieben Restore-Boots bestanden. Über die gesamte Lastreihe lagen zwischen zwei bestätigten Transaktionen zeitweise bis zu 4,13 s auf Thin und 6,46 s auf Thick. Die Freeze-Dauer allein beschreibt die Gastlatenz unter Last also nicht vollständig.

Im Firecracker-Cluster entfernte die Aufbewahrungsregel zwei geplante Vorgänger. Je Vorgänger fehlten nach der Bereinigung alle drei privaten Indizes und sechs exklusive Chunks. Der isolierte Restore bis zur SQL-Prüfung dauerte für den manuellen und den geplanten Delta-Nachfolger im Verzeichnis 12,33 und 12,06 s, über SSH 12,56 und 11,92 s, über S3 11,87 und 12,08 s. Rein manuelle Sicherungen bleiben vor automatischem Ablauf geschützt.

Im ersten Verzeichnislauf öffnete `lvs` während des Referenzabbaus ein DRBD-Gerät. Der Runner brach ab, der nächste Versuch las die vollständige Basis. Mit auf das Host-PV begrenztem LVM-Scan gelangen die Deltas. Der Lesebegrenzer auf B belastete beim ersten Vollscan genau 120 MiB bei 8 MiB/s. Die letzte Disk endete 15,66 s nach dem Schnitt. Das manuelle Delta las 24 MiB, davon null Archivbytes. Die zehn bestätigten Freeze-Fenster im Verzeichnislauf lagen zwischen 1,11 und 1,62 s.

Die Läufe mit 100 GiB und 1 TiB stehen bis zur Hardwareabnahme aus. Sie verwenden ein größeres RAW-Journal und längere Schreibintervalle. Für den Vergleich zählen die folgenden Kriterien:

| Nachweis | Fälle und Erfolgskriterium |
| --- | --- |
| Korrektheit | In QEMU 8 GiB Thin und Thick, auf geeigneter Hardware zusätzlich 100 GiB und 1 TiB. Erste Aufnahme, 0, 4 und 256 MiB Änderungen, verteilte kleine Schreibvorgänge, Discard und vollständiges Überschreiben. Jede rekonstruierte Disk einschließlich abgehängter Volumes mit dem Referenzschnitt vergleichen. |
| Einsparung | Auf einer unveränderten Thin-Disk nach dem Erstlauf null Gastbytes lesen. Bei einem einzelnen geänderten, ausgerichteten 4-MiB-Prüfblock genau diesen Block lesen. Metadaten-I/O, unvermeidbare Änderungen anderer Disks, Indexzugriffe und Uploads separat ausweisen. Thick als Vollscan-Kontrolle. |
| Restore und Retention | Verzeichnis, SSH und S3 jeweils manuell und per Policy prüfen. Parent-Manifest regulär auslaufen lassen, unreferenzierte Objekte bereinigen, beide Datenhosts abschalten und auf einem isolierten dritten Host wiederherstellen. Diskvergleich vor dem Boot, danach SQL-Marker vor und nach dem Schnitt prüfen. |
| Unterbrechungen | Absturz vor und nach Referenzwechsel, Metadatenfreigabe, `released`, Manifest-Put und Bestätigung. Zweimalige Recovery, verlorene Antwort, konkurrierender Slot, falsche UUID, fremder Nachkomme, fehlender Chunk, abgelaufener Parent und alte Runner-Version. Kein Doppelbackup, keine fremde Löschung, kein Startrecht aus einem Backup. |
| Fristen und Betrieb | Mit kontrollierter Uhr knapp unter, auf und über der Frist testen. Reale Drosselung, blockierten Store, Resync und beide Wechselrichtungen prüfen. Unverändertes Freeze-Fenster und unveränderte Pre-Copy-Rückgabe belegen. Warnungen für Vollscan-Grund, letzte bestätigte Sicherung, Reserve und offenen Abbau in die bestehende HA-Überwachung einordnen. |

Go-, Race-, Zustandsmodell- und Mutationstests um die neuen Übergänge erweitern. Zwei unabhängige Reviews prüfen einerseits Besitz, Referenzabbau und Recovery, andererseits Datenvollständigkeit, Fristen und Restore. Die Laborergebnisse und die großen Hardwareläufe getrennt ausweisen. Für den betreuten Einsatz gelten weiterhin die [Abnahmekriterien aus 6.8](../tasks/drbd-ha.md#vom-labor-zum-einzelpilot).

### 6.14. Phase 6.6: Poolreserven und Alarme

**Seit 6.6.4 entscheidet jeder Datenhost anhand einer frischen Messung.** 200 GiB freie Thin-Daten auf A helfen nicht, wenn B keine Metadaten mehr anlegen kann. Der disklose Witness braucht keine LVM-Abfrage.

Die Reihenfolge ist bewusst: erst messen, dann die Rechnung mit den heutigen Entscheidungen vergleichen, zuletzt neue Sperren aktivieren. 6.5 verwendet dieselbe Prüfung für spätere Volume-Änderungen. 6.6 verändert weder Disks noch Startrechte, Fencing oder DRBD-Quorum. Die [Hardwareabnahme](../tasks/drbd-ha.md#vom-labor-zum-einzelpilot) bleibt separat.

#### 6.6.1: Einen Poolbericht pro Host erheben

Der interne Runner-Aufruf `POST /vm/pool-report-v1` liest die konfigurierten LVM-Ziele ohne Registry-Sperre. Er verwendet dieselben Messungen wie die Platzprüfungen und der Backup-Pfad. Der Bericht kann während einer Änderung mehrere Zeitpunkte abbilden und gilt nie als Reservierung. Ein Bericht enthält Messzeit, Ziel, Identität, Zustand und folgende Größen:

| Ressource | Messung | Wofür sie reicht |
| --- | --- | --- |
| VG | VG-UUID, Extent-Größe, gesamte und freie Extents | Thick-LVs, klassische Snapshot-Bereiche und tatsächlich mögliche Erweiterungen. Freie VG-Extents sind noch kein freier Platz im Thin-Pool. |
| Thin-Daten | Pool-LV-UUID, Chunk-Größe, Größe, Belegung und freie ganze Chunks | Neue Mappings und Kopien beim Überschreiben geteilter Blöcke. |
| Thin-Metadaten | Eigene Größe, Belegung und freier Rest | Separates Budget für Mappings. Die heutigen 64 Byte je Chunk sind eine Schätzung. Messwerte und Schätzung getrennt ausgeben. |
| Betriebszustand | Aktiv, schreibbar, gesund, Zeroing, Messfehler und Alter | Ein ungesunder Pool meldet den Grund auch dann, wenn noch Platz frei ist. |

Aliase aus [volumes.json](../tasks/volumes.md) vor der Rechnung auf dasselbe Ziel auflösen. Pro Host eine VG nur einmal zählen, auch wenn sie Thick und mehrere Thin-Pools enthält. UUID-Wechsel unter gleichem Namen macht alte Beobachtungen ungültig. Identität vor einem Eingriff erneut mit dem Claim bzw. Beleg abgleichen. Widersprüchliche Aliase, unvollständige Berichte, ungültige Prozentwerte und Überlauf ergeben `unknown`, nie einen positiven Platznachweis.

Zuerst die heutige Rundungsreserve von 0,01 Prozentpunkten erhalten. Im Labor `lvs` mit den Blockzählern des aktiven Thin-Pools aus `dmsetup status` vergleichen, besonders bei großen Pools und fast vollen Metadaten. Bei genauerer Messung nur umstellen, wenn Identität, Einheiten und Fehlerfälle nachgewiesen sind. Keine Blockscans, kein `thin_dump` und keine reservierte Metadatenkopie für die Überwachung.

Im [KVM-Test](../reference/testing.md) hielten wir die Registry während aller 90 Berichte exklusiv gesperrt. Zwei Aliase für denselben Thin-Pool und ein Thick-Ziel in derselben VG brauchten pro Bericht drei Aufrufe: `vgs`, Poolwerte und LV-Inventar. Die Zeiten messen den Runner ohne Transport.

| Thin-LVs à 16 MiB | p50 | p95 |
| ---: | ---: | ---: |
| 1 | 163,58 ms | 187,99 ms |
| 10 | 144,06 ms | 180,20 ms |
| 100 | 167,84 ms | 212,25 ms |

Auf dem 1-GiB-Pool meldete der Runner gegenüber `dmsetup status` 128 bis 192 KiB weniger freie Daten und 256 bis 640 Byte weniger freie Metadaten. Bei 100 LVs fehlten für das vollständige Überschreiben 1.030.094.848 Byte. Die Projektion zählt auch fremde Thin-LVs und vorsichtshalber alle Schnitte. Sie beschreibt den ungünstigsten Fall, keine bereits erfolgte Belegung.

Zwei separate Grenzfälle: Auf einem dünn belegten 1-TiB-Pool mit 1-MiB-Chunks lag die Datenreserve durch die Prozent-Rundung 209 MiB unter dem freien Platz laut Kernel. Auf einem 32-GiB-Pool mit 35,94 % Datenbelegung und 91,02 % Metadatenbelegung meldete der Runner 376.192 statt 376.832 freie Metadatenbytes. Für 16 GiB zusätzliche Writes reichten die Daten, aber nach der Schätzung fehlten 16.401.024 Byte Metadaten. Der Sparse-Test misst keine Schreibgeschwindigkeit auf Zielhardware.

#### 6.6.2: Aus freiem Platz ein Auftragsbudget berechnen

Der Runner berechnet je Ressource **frei laut Inventar − offene Zusagen − zusätzlicher Bedarf bis zum höchsten gleichzeitigen Verbrauch − Betriebsreserve**. Erst nach der Rechnung auf zulässige Zuteilungseinheiten abrunden. Bedarf je Disk vorher aufrunden, bei HA wie bisher auf das gemeinsame Vielfache von Extent und Chunk. Fehlbetrag und begrenzende Ressource ausgeben, auch wenn mehrere Grenzen verletzt sind. Kein Addieren von Bytes aus verschiedenen Pools oder Hosts.

Beispiel für den Datenanteil: Von 100 GiB frei bleiben nach 32 GiB offenen Zusagen, 48 GiB zusätzlicher Schreiblast und 10 GiB Betriebsreserve noch 10 GiB. Bei 64-KiB-Chunks entsprechen die 48 GiB allein 786.432 neuen Mappings, also geschätzt 48 MiB Metadaten. Mit 40 MiB freien Metadaten scheitert der Auftrag bereits vor deren Reserve. Die Prozentgrenze kann ihn unabhängig davon sperren.

| Vorgang | Gleichzeitig zu deckender Bedarf |
| --- | --- |
| Lokale Erstellung, Import, Restore, Wachstum | Neue Extents bzw. mögliche Schreibmenge, parallele Schreiber und noch vorhandene alte Kopien. Root-Größe und Ausrichtung weiter strikt prüfen. |
| Backup und Migration | Schreibbare Originale, gehaltene Referenz, neuer Schnitt und mögliche Änderungen bis zum Abbau. Bei Thick den tatsächlich angeforderten COW-Bereich und dessen Füllstand prüfen. Lokale Snapshot-Größe nicht auf HA übertragen. |
| HA-Aufnahme und Pre-Copy | Originale, gerundete Replikate einschließlich DRBD-Zuschlag auf beiden Seiten, Quellschnitte und parallele Runden. Auch abgehängte Disks berücksichtigen. |
| Rejoin und Resync | Vollständiges Beschreiben des Ziel-Backings erlauben können, auch bei zuvor leerem Thin-LV. Dieselbe Schreibmöglichkeit nicht erneut als separaten Resync addieren. |
| Rückgabe | Bis zur bestätigten Übergabe Replikate, lokale Rückschreibziele und Kandidaten berücksichtigen. Für Dateien weiterhin `haDiskDemand` nach Dateisystem verwenden. Erst nach bestätigtem Abbau Platz gutschreiben. |

`ha-space-v1.json`, HA-Journale, Claims und aktive `thinWrites` bleiben die Quellen. Eine Replikazusage entweder aus dem Journal oder aus dem Hold berechnen. Nur ein passender Beleg mit UUID, Ziel und Größe ersetzt die Zusage durch eine tatsächliche Zuteilung. Bei Thick sind zugeteilte Extents bereits abgezogen. Ein angelegtes Thin-LV garantiert dagegen keinen Platz für spätere Writes. Wegen geteilter Blöcke niemals einfach `virtuell − belegt` als maximalen Zuwachs annehmen. Den konservativen Ansatz aus `checkHACapacity` einschließlich fremder LVs beibehalten. Nur nachweislich unveränderliche, gebundene Schnitte ausnehmen. Bei unklarer Überschneidung lieber zu viel berechnen und den Grund anzeigen.

Die Vergleichsrechnung aus 6.6.2 ist jetzt verbindlich. Für die Platzierung ohne LV-Belege zählen alle offenen Replikazusagen. Der Hostbericht gleicht dagegen Belege und Inventar ab. Bei Thick liest er das Inventar vor den freien Extents, damit eine neue Zuteilung nicht aus beiden Rechnungen verschwindet. Der Bericht ist auch im Rejoin-Wartungsmodus verfügbar.

#### 6.6.3: Betriebsgrenzen und Alarme erproben

Vorschlag für das Labor, noch keine Produktionswerte. Für Thin-Daten und Metadaten gilt jeweils die strengste zutreffende Stufe. Für Thick zählen freie VG-Extents und die Auslastung aktiver Snapshots. Eine vollständig zugewiesene VG allein macht einen gesunden Thin-Pool nicht unbrauchbar.

| Auslöser | Reaktion |
| --- | --- |
| Ab 70 % belegt oder Reserve voraussichtlich in weniger als 24 Stunden erreicht | Warnen und Wachstum prüfen. |
| Ab 85 % oder weniger als zwei Stunden bis zur Reserve | Bereitschaft alarmieren, größte offene Zusagen und Backup-Fenster prüfen. |
| Ab 90 %, auch nach prognostizierter zusätzlicher Belegung, oder Mindestreserve unterschritten | Neue platzintensive Arbeit am betroffenen Ziel ablehnen. Bei akutem Druck sofort alarmieren. |
| Zustand unbekannt, Pool schreibgeschützt, Zeroing fehlt oder LVM meldet Fehler | Neue Zuteilung verweigern. Messausfall und tatsächliche Erschöpfung getrennt melden. |

Absolute Mindestwerte für VG, Daten und Metadaten getrennt pro Ziel unter `pool_options` planen. Für den Pilot anhand maximaler gemessener Zunahme während Erkennung, Alarmzustellung und Eingriffszeit plus Abbaubedarf festlegen. Auf ganze Einheiten aufrunden. Bei der HA-Aufnahme für Backups weiterhin mindestens 16 MiB und 10 % des beim Eintritt freien Budgets schützen. Für denselben Zweck den höheren Grenzwert nehmen, verschiedene gleichzeitig nötige Reserven addieren. Keine stillschweigende Absenkung durch eine lokale Einstellung.

Im bestehenden [Monitoring](../tasks/prometheus.md) `srv_ha_pool_free_bytes` und `srv_ha_backup_min_reserve_bytes` mit ihrer bisherigen Bedeutung erhalten. Für lokale und HA-Pools gemeinsam Größe, physisch frei, zugesagt, Reserve, zuteilbar und letzte erfolgreiche Messung ausgeben. Als Labels genügen ein stabiler konfigurierter Poolname und die Ressource (`vg`, `data`, `metadata`), der Host kommt vom Scrape-Ziel. Keine UUIDs, Auftragsschlüssel oder Fehlertexte als Labels. Admin-`status` zeigt zusätzlich Aliase, Messalter und Ablehnungsgrund. Keine zusätzliche Abhängigkeit von srv-front oder Prometheus für die Zulassung.

Als Startwert alle 30 Sekunden beobachten, nach zwei ausgefallenen Intervallen veraltete Werte kennzeichnen. Scrapes lösen keine LVM-Kommandos aus. Prometheus wertet die Abnahme des freien Platzes über 15 Minuten und zwei Stunden aus. Nur bei ausreichenden Messpunkten und fallender Tendenz prognostizieren. Bei Erweiterung, Identitätswechsel oder Messlücke das betroffene Fenster verwerfen. Fehlende Serien, fehlende Grenzwerte und ausgefallene Ziele separat prüfen. Entwarnung nach fünf Minuten stabil unter der jeweiligen Schwelle mit drei Prozentpunkten Abstand. Alarmverzögerungen gelten nie für die direkte Platzprüfung.

Der lokale Sampler und die [Prometheus-Regeln](../tasks/prometheus.md#monitor-local-and-ha-storage-pools) melden die Stufen unabhängig von der Zulassung. Im KVM-Gast benötigten 30 Berichte je Größe mit 1, 10 und 100 Thin-LVs jeweils drei LVM-Aufrufe (Median 160,13 / 156,67 / 184,00 ms, p95 183,74 / 199,54 / 226,12 ms). Nach 8 MiB Änderungen meldete der klassische 16-MiB-Snapshot 50,24 %. Die Zustellung an einen realen Alarmempfänger und die Reaktionszeit auf Zielhardware stehen aus.

#### 6.6.4: Neue Arbeit unter der bestehenden Sperre zulassen

1. Im Runner die gemeinsame Rechnung in `admitPoolSpace`, Root- und Snapshot-Prüfungen, `checkLVReserves`, HA-Platzierung, `checkHACapacity` und `returnCapacity` verwenden. Fachliche Prüfungen für Besitz, Identität, Fristen und Snapshot-Gesundheit bleiben am Aufrufort. Nur die Platzrechnung zusammenführen.
2. Unter der bestehenden Sperrreihenfolge aktive Schreiber **vor** dem freien Platz erfassen, frisch prüfen und die Zusage vor Freigabe der Sperre veröffentlichen. Keine Registry-Sperre über Kopie, Peer-RPC oder Gast-Freeze halten. Zwei gleichzeitig einzeln passende Aufträge dürfen zusammen die Reserve nicht verbrauchen. Andere Pools bleiben arbeitsfähig.
3. Für geplante HA-Änderungen mit Bedarf auf beiden Hosts erst beide lokalen Zusagen an dieselbe Ressource, Generation und Anfrage binden. Bei Ablehnung auf B die eigene Zusage auf A kontrolliert zurücknehmen. Bei Antwortverlust den bestehenden Auftrag nachlesen, keine zweite Reservierung anlegen. Ungeklärte Zusagen über Neustarts behalten. Bei rein lokalem Schnitt nur dort COW berechnen, die Replikationsreserve des Peers separat prüfen.
4. Vor Freeze, Übergabe und weiterer Zuteilung erneut prüfen. Während der Kopie die bestehenden Druckwächter verwenden. Bei Reserveverlust keine neue Runde beginnen, den Gast über den vorhandenen Freigabepfad lösen und nur eigene bestätigte Ressourcen abbauen. Der Wechsel von Delta auf Vollscan darf wie bisher nur vor Freeze und nach erfolgreicher neuer Prüfung erfolgen.

Lokale Thin-Datenvolumes dürfen virtuell überbuchen. Auf dem konfigurierten HA-Ziel gilt die Vollbelegung auch nach der Übergabe und für lokale Aufträge über andere Aliase. Der Runner verschiebt bestehende Gäste nicht. Er verweigert neue Arbeit, sobald die Projektion 90 % erreicht oder die gerundete Mindestreserve unterschreitet. Beim Backup gilt für denselben Zweck die höhere Reserve.

Lokale Offsite-Backups prüfen vor dem Freeze alle gleichzeitig benötigten Schnitte pro Ziel. Die Vorprüfung reserviert nichts. Bei der Zuteilung prüft der Runner erneut und hält für Thin-Schnitte eine Schreibzusage bis zum Abbau. Bei HA schützt eine persistente Poolsperre den Schnitt über Freeze und Thaw hinweg. Die Registry bleibt währenddessen für andere Pools frei.

Lehnt der zweite Datenhost ein kaltes `ha enable` vor der LV-Zuteilung nachweislich ab, sperren beide Runner den alten Auftrag gegen verspätete Befehle. Erst nach bestätigter Rücknahme darf die lokale VM wieder starten. Bei einer verlorenen Reservierungsantwort prüft srv die Boot-ID, das Journal und die zugehörigen Platzreservierungen. Eine vorhandene Platzierung allein reicht nicht.

Vor einem geplanten Wechsel prüft srv beide Datenhosts vor dem Stoppen und vor der Freigabe des bisherigen Besitzers. Eine bereits entschiedene Übergabe darf auch bei neuem Platzdruck abschließen. Beim Rejoin prüft der zurückkehrende Host vor einer neuen Datenverbindung, ob alle Thin-LVs vollständig beschrieben werden können. Die Verbindung zum Witness und die Beobachtung einer laufenden Synchronisierung brauchen keine neue Zusage.

#### 6.6.5: Platzdruck und Wiederanlauf beherrschen

Eine Sperre betrifft neue Belegung. Status, Stoppen, Thaw, bestätigter Abbau und Recovery bleiben erreichbar. Benötigt die Recovery zusätzlichen Platz, muss sie eine frühere Zusage nachweisen oder neu prüfen. Bei einem ausgefallenen Peer keine neue beidseitige Zusage aus alten Messwerten ableiten. Die manuelle Notübernahme bleibt an ihre bisherigen Nachweise gebunden und darf keine Antwort des abgeschalteten Hosts voraussetzen. Laufende DRBD-Replikation weder stoppen noch als frei gewordenen Platz verbuchen.

Der Runner prüft die Belege bei jeder neuen Zuteilung und im Poolbericht, also auch beim ersten Zugriff nach einem Neustart. Eine flüchtige Schreibzusage zählt, solange ein Prozess die Dateisperre hält. Auch ein Kindprozess kann sie nach dem Tod des Runners noch halten. Bei widersprüchlichen Größen, fehlender HA-Reservierung oder abweichender LV-Identität sperrt der Runner neue Belegung am betroffenen Ziel. Der Poolbericht fordert eine Betreiberprüfung an und weist dort keinen freien Platz aus.

Nach einem Runner-Absturz darf nur derselbe `allocate`-Auftrag auf demselben Host-Boot fortfahren. Der Runner vergleicht die bestätigten LVs mit dem Journal und prüft, dass alle noch ausstehenden Namen frei sind. Vor jedem `lvcreate` prüft er die Kapazität für alle noch fehlenden Disks. Existiert ein LV ohne gespeicherte UUID, bleibt es unangetastet, auch wenn Name und Tags passen.

Die Betriebsanleitungen für [lokale Volumes](../tasks/volumes.md#respond-to-space-pressure-or-uncertain-recovery) und [DRBD-HA](../tasks/drbd-ha.md#platzdruck-und-wiederanlauf) beschreiben die Schreibprobe, die Prüfung der Belege und die Freigabe nach einer neuen Messung. srv schaltet bei Platzdruck keine Gäste ab, löscht keine Backups und erweitert keine Pools selbst.

#### 6.6.6: Abnahme und Einführung

| Prüfung | Erfolgskriterium |
| --- | --- |
| Go, Race, Zustandsmodelle und Mutationen | Jeweils knapp unter, auf und über jeder Grenze. Rundung, Überlauf, Aliaswechsel, fremde LVs, gleichzeitige lokale und HA-Aufträge, verlorene Antworten und zweimalige Recovery. Fehlende oder doppelt verrechnete Zusagen gezielt erkennen. |
| QEMU `lifecycle` und `cluster` | Auf Wegwerfgeräten VG, Thin-Daten und Metadaten einzeln verknappen. A ausreichend/B knapp und umgekehrt, laufender lokaler Gast als Konkurrent, zweiter unabhängiger Pool als Kontrolle. Ablehnung vor Freeze bzw. sauberer Abbruch danach. Keine fremden Löschungen oder verwaisten Sperren. |
| DRBD und Firecracker | Während Backup, Pre-Copy, Rückgabe und Resync Platzdruck erzeugen. Gastantwort und bestätigte Writes extern prüfen. Blockierte I/O trotz laufendem Prozess erkennen. Nach Entlastung beide Richtungen wiederholen, Disks einschließlich abgehängter Volumes vergleichen und isoliert bis SQL wiederherstellen. |
| Alarmkette | `promtool` für Grenzwerte, schnelle Zunahme, Datenlücken, Erweiterung und Entwarnung. Autoextend aus, erfolgreich und ohne freie Extents testen. Zeit vom Grenzübertritt bis zur Zustellung und Entwarnung am Testempfänger messen. |
| Kosten | Gleiche Schreiblast mit und ohne Beobachtung. LVM-Aufrufe, Sperrwartezeit, p95/p99 von `fsync`, Freeze-Dauer und maximalen realen Verbrauch gegen die Prognose stellen. Jede Unterschätzung vor Freigabe klären. |

Zunächst Runner und lesende Anzeige auf beiden Hosts aktualisieren, danach Regeln und Empfänger testen. Neue Prüfungen erst nach dem Vergleich aus 6.6.2 aktivieren. Alte Runner dürfen fehlende Felder nicht als freie Kapazität auslegen. Für neue beidseitige Zusagen vorab die Fähigkeit beider Runner prüfen. Bei Problemen neue Aufträge anhalten, laufende Aufträge mit kompatibler Version abschließen und Zusagen abgleichen. Kein Downgrade mit offenen Aufträgen und keine Rückkehr zu einer schwächeren Platzprüfung.

Zwei unabhängige Reviews prüften die Kapazitätsrechnung und den Wiederanlauf sowie die Aussagekraft der Last- und Alarmtests. Die Korrekturen verhindern, dass srv bestätigte Thin-Replikate doppelt anrechnet, nach der Übergabe einen geänderten Pool-Alias akzeptiert oder beim Neustart die Standby-Zuordnung verliert.

Im KVM-Labor bestanden die lokale Migration, sechs Druckfälle bei der HA-Umstellung und der Live-Rejoin in beiden Richtungen. Die sechs Restore-Szenarien für Verzeichnis, SSH und S3 erreichten SQL in 9,38 bis 12,36 Sekunden. Der separate Delta-Test aus 6.4 bestätigte fünf Restores und höchstens 713 ms zwischen extern bestätigten Schreibvorgängen. Die [Testübersicht](../reference/testing.md#pool-capacity-and-alert-delivery-666) enthält die Aufrufe, Messwerte und Grenzen des Versuchs.

Die Freigabe auf Zielhardware folgt in 6.8. Dort fehlen noch Lasttests mit 100 GiB und 1 TiB, die Messung der echten Alarm- und Reaktionszeit und die physische Abschaltprobe.

### Vorschlag nach der HA-Abnahme: Orb-Start aus dem Objektstore

Der erste Versuch soll klären, ob ein Orb auf einem Host ohne lokales Basisimage schneller bereit ist, wenn srv nur die benötigten Blöcke lädt. Ein unveränderliches, per Digest gebundenes S3-Image versorgt einen gemeinsamen Lesecache. Jeder Orb schreibt ausschließlich in seinen eigenen lokalen Bereich. Als Vergleich dienen die heutige vollständige Hydrierung und ein lokaler Btrfs-Reflink. Bei Einzelstarts und parallelen Starts mit kaltem und warmem Cache zählen die Zeit bis zur ersten Gastantwort, S3-Anfragen, übertragene Bytes und lokaler Platz je Orb. Fehlende oder beschädigte Blöcke dürfen nie als Nullen erscheinen.

Ein späterer Versuch kann Schreibzugriffe wie bei [LSVD, EuroSys 2022](https://doi.org/10.1145/3492321.3524271) lokal protokollieren und in geordneten Objekten bündeln. Bei Verlust der Cache-SSD kann selbst nach einem bestätigten Flush der letzte Teil der Schreibfolge fehlen (Abschnitt 3.4). Diese Garantie reicht für entbehrliche Daten, ersetzt aber weder synchrones DRBD noch ein unabhängiges Backup. Der Versuch ist keine Voraussetzung für 6.3f.

## Tests, Messwerte und Rollout

Die [Testübersicht](../reference/testing.md) beschreibt Voraussetzungen und Aufrufe. Zuerst `TestMigrationStateMachine` und `TestVolumeStateMachine` um laufende Runden, neue Disk-Zuordnungen und verlorene Antworten erweitern. Nach jedem simulierten Abbruch die Recovery zweimal ausführen und dieselben Besitzer, Daten und Sperren erwarten. Danach `go test ./...` und die betroffenen Pakete mit `-race` ausführen.

Für echte Btrfs-, LVM- und Firecracker-Abläufe die bestehenden QEMU-Szenarien `cluster` und `lifecycle` erweitern. DRBD separat mit `drbd` und `drbd-vm` sowie zusätzlichem Witness testen. Nur Wegwerfgeräte verwenden. Vorher und nachher dieselbe Schreiblast, Datenmenge und Bandbreite verwenden. Ergebnisse nach Storage-Typ und Verfahren vergleichen.

[Prometheus](../tasks/prometheus.md) erhält aggregierte Zähler für wartende und aktive Transfers, Drosselzeit, gelesene, geschriebene und übertragene Bytes, Full-Scan-Gründe und Snapshot-Alter. Runde, letzter bestätigter Stand, nächste Ausführung, geschätzte und gemessene Downtime gehören in Status und Ereignisse. Keine Tokens oder beliebigen VM-Namen als neue Metriklabels.

Neue Runner- und Transferfähigkeiten explizit aushandeln. Erst Runner und empfangende Dienste aktualisieren, dann Quellen und Frontend. Gemischte Versionen vor Quellstopp testen. Bestehende Datenbanken und laufende Cold-Migrationen müssen nach dem Upgrade lesbar bleiben. Vor Downgrade neue Aufträge beenden, Referenzen bereinigen und inkompatible Disk-Zuordnungen zurückführen. Keine alten Binärdateien auf unbekannte Zustände loslassen.

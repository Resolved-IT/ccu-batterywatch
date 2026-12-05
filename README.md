# BatteryWatch für CCU3 / OpenCCU

Zusatzsoftware (Add-on) für die Homematic-Zentrale: sendet die Batteriewerte deiner Homematic- und Homematic-IP-Geräte
an [BatteryWatch](https://batterywatch.resolved-it.de) – „Batterie schwach“, Spannung (wo das Gerät sie meldet) und
Erreichbarkeit. BatteryWatch warnt dich rechtzeitig, bevor eine Batterie leer ist.

*Status: Beta. English below.*

## Was übertragen wird
- Pro batteriebetriebenem Gerät: Name und Raum (nur mit CCU-Benutzer, sonst Gerätetyp + Kurzkennung), Hersteller eQ-3,
  Gerätetyp, Firmware und eine pseudonyme ID. Statt der Geräteadresse ein Abgleichschlüssel (HMAC mit einem Schlüssel
  deines Haushalts): sieht auch Home Assistant dasselbe Gerät, wird es in BatteryWatch ein Gerät.
- Werte: `LOW_BAT`/`LOWBAT`, `OPERATING_VOLTAGE` bzw. `BATTERY_STATE` (Volt, nie in Prozent umgerechnet), `UNREACH`.
- Servicemeldungen der Zentrale (ab 0.4.0, nur mit BatteryWatch Plus und eingeschaltet in der App): für **alle** Geräte,
  auch solche mit Netzteil – nicht erreichbar, Konfiguration ausstehend, Update ausstehend, Sabotage, Duty Cycle
  (Gerät oder Zentrale ab 98 %) und andere `ERROR_*`-Meldungen, mit Name, Raum und Gerätetyp. Gelesen aus dem
  Wartungskanal `:0` (gecachte Werte) und `listBidcosInterfaces`; ohne Plus wird nichts davon gelesen oder gesendet.
- **Nicht** übertragen: Geräteadressen/Seriennummern, andere Zustände, Programme, IP-Adressen.
- Nur lesen: die Zentrale wird über `listDevices`/`getParamset`/`listBidcosInterfaces` (gecachte Werte, kein Funkverkehr) und die
  WebUI-Leseaufrufe `Device.listAllDetail`/`Room.getAll` gelesen. Keine Kommandos, keine Skripte, kein offener Port;
  nur ausgehende HTTPS-Verbindungen zu BatteryWatch.

## Installieren
1. `batterywatch-ccu-<version>.tar.gz` unter [Releases](https://github.com/Resolved-IT/ccu-batterywatch/releases/latest) herunterladen.
2. WebUI → Einstellungen → Systemsteuerung → Zusatzsoftware → Datei auswählen → Installieren. Die Zentrale startet neu.
3. Zusatzsoftware → BatteryWatch → **Einstellen**: mit einem CCU-Benutzer anmelden, in der App (Einstellungen →
   Connectoren) einen Kopplungscode erzeugen und eintragen. Der Connector startet innerhalb einer Minute; die Seite
   zeigt danach Geräteanzahl und letzten Versand.
4. Optional auf derselben Seite: ein CCU-Benutzer mit Gastrechten für Namen und Räume (wird beim Speichern an der
   Zentrale geprüft; das Passwort wird nie wieder angezeigt).

Ohne WebUI geht es auch per SSH: `/usr/local/addons/batterywatch/bin/batterywatch-ccu pair XXXX-XXXX`.

Unterstützt: CCU3 (armv7), OpenCCU auf Raspberry Pi 64 Bit (arm64) und x86 (amd64). CCU2 nicht.

## Zeitverhalten
Inventar und alle Werte beim Start und alle 6 Stunden; gecachte Werte alle 2 Minuten, Änderungen gebündelt (5 Minuten),
ein neues „Batterie schwach“ nach 30 Sekunden; Heartbeat alle 15 Minuten. Servicemeldungen: mit jeder Abfrage
(2 Minuten) geprüft, gesendet bei Änderung und mit jedem Heartbeat. Warteschlange übersteht Neustarts
(5000 Ereignisse / 7 Tage). Läuft mit niedriger Priorität und kleinem Speicherlimit.

## Prüfen ohne Senden
`batterywatch-ccu scan` liest die Zentrale wie der Connector und zeigt nur Zahlen je Gerätetyp (keine Adressen, keine Namen).

## Entwicklung
`go test ./...`, Paket bauen mit `./build.sh` (Go 1.24+). Fehler und Wünsche: [Issues](https://github.com/Resolved-IT/ccu-batterywatch/issues).

---

# BatteryWatch for CCU3 / OpenCCU (English)

CCU add-on that sends the battery values of your Homematic and Homematic IP devices (low flag, voltage where reported,
reachability) to BatteryWatch. Reads the CCU only (cached values, no radio traffic), never controls anything, no open
port, outbound HTTPS only. Device addresses never leave the CCU; a match key (HMAC with a household key) lets
BatteryWatch merge a device that Home Assistant reports too. Download `batterywatch-ccu-<version>.tar.gz` from
[Releases](https://github.com/Resolved-IT/ccu-batterywatch/releases/latest) and install it via WebUI → Settings → Control panel →
Additional software, then **Settings** of the add-on: sign in with a CCU user, enter a pairing code from the app and,
optionally, a CCU user with guest rights for names and rooms. Since 0.4.0, with BatteryWatch Plus and switched on in the
app, it also sends the CCU's service messages of all devices, mains devices included (unreachable, config pending,
update pending, sabotage, duty cycle of a device or of the CCU from 98 %, other `ERROR_*` flags), read from the cached
maintenance channel and `listBidcosInterfaces`; without Plus none of this is read or sent. Supported: CCU3 (armv7), OpenCCU arm64 and amd64.

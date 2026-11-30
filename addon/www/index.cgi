#!/bin/tclsh
# Settings page of the BatteryWatch add-on (Zusatzsoftware → BatteryWatch → Einstellen). The CCU web server runs
# .cgi files with tclsh; this hands the request (CGI environment, body) to the add-on binary, which checks the
# WebUI session itself.
if {[catch {exec /usr/local/addons/batterywatch/bin/batterywatch-ccu cgi <@ stdin >@ stdout 2>@ stderr}]} {
    puts "Status: 500 Internal Server Error"
    puts "Content-Type: text/plain; charset=utf-8"
    puts ""
    puts "BatteryWatch: settings page not available"
}

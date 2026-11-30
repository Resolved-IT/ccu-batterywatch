#!/bin/tclsh
# Adds or removes the BatteryWatch tile under Einstellungen -> Systemsteuerung. The WebUI lists the entries of
# /etc/config/hm_addons.cfg (a Tcl "array get" list: id -> {ID .. CONFIG_URL .. CONFIG_NAME .. CONFIG_DESCRIPTION
# {de .. en ..}}), the same format ::HomeMatic::Addon::AddConfigPage writes. Other add-ons' entries stay untouched;
# an unreadable file is left alone. Usage: register.tcl add|remove
set file /etc/config/hm_addons.cfg
set id batterywatch

array set addons {}
if {[file exists $file]} {
  set fd [open $file r]
  set content [read $fd]
  close $fd
  if {[catch {array set addons $content}]} {
    puts stderr "BatteryWatch: $file is not readable as add-on list, left unchanged"
    exit 1
  }
}

switch -- [lindex $argv 0] {
  add {
    # HTML entities and no single quotes: the WebUI puts the description into a JavaScript string
    set addons($id) [list ID $id CONFIG_URL /addons/$id/index.cgi CONFIG_NAME BatteryWatch \
      CONFIG_DESCRIPTION [list \
        de "<li>Batteriest&auml;nde an BatteryWatch senden</li><li>Koppeln, Status, Namen und R&auml;ume</li>" \
        en "<li>Send battery levels to BatteryWatch</li><li>Pairing, status, names and rooms</li>"]]
  }
  remove {
    if {![info exists addons($id)]} { exit 0 }
    unset addons($id)
  }
  default {
    puts stderr "usage: register.tcl add|remove"
    exit 2
  }
}

set fd [open $file.tmp w]
puts -nonewline $fd [array get addons]
close $fd
file rename -force $file.tmp $file

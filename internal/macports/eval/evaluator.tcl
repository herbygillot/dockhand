namespace eval ::dockhand {
    # probe loads the macports package without initializing it and says
    # which Base it is, so the version can be judged before mportinit
    # reads the host's configuration.
    # tool_readings are the kernel's full version and the developer tools'
    # versions as Base has read them so far, which a patch list's scope
    # names (#194), each with its state: pending, Base not having read it;
    # read, with its value, which can be empty, as xcodeversion is where
    # Base found no Xcode; or absent, neither. Base reads the tools only
    # when first asked, by a read trace that runs xcode-select and
    # xcodebuild: one still pending is left alone, since reading it here
    # would answer for every modelled context what each must ask itself
    # (info exists fires it too). Asked after an evaluation, it says
    # whether anything up to then read them: once read they stay read, so
    # a later evaluation that didn't is said as read, which compares only
    # with the same values, never as not read.
    proc tool_readings {} {
        set readings [dict create]
        foreach {key variable} {os_version ::macports::os_version xcode ::macports::xcodeversion xcodeclt ::macports::xcodecltversion} {
            if {[trace info variable $variable] ne ""} {
                dict set readings $key [list pending ""]
            } elseif {[info exists $variable]} {
                dict set readings $key [list read [set $variable]]
            } else {
                dict set readings $key [list absent ""]
            }
        }
        return $readings
    }

    proc probe {} {
        package require macports
        return [base_version]
    }

    # base is the directory an overlay's shared files resolve to, the
    # base workspace whose _resources the overlay links; reads there are
    # reads of the captured tree. It is the root itself for a base.
    proc initialize {root {base ""}} {
        variable source_root [file normalize $root]
        variable base_root [file normalize [expr {$base eq "" ? $root : $base}]]
        # The roots as given, which a path made from them names unresolved.
        variable source_given $root
        variable base_given [expr {$base eq "" ? $root : $base}]
        package require macports
        check_startup
        variable recording_paths
        if {$recording_paths} { bootstrap_wrap }
        set failed [catch {mportinit} detail]
        if {$recording_paths} {
            bootstrap_unwrap
            bootstrap_settle
        }
        if {$failed} { incompatible "initialization failed: $detail" }
        check_initialized
        # The dispatcher goes into every worker first, before the model
        # and observation add theirs: leave traces run in the order they
        # were added.
        trace add execution ::macports::worker_init leave ::dockhand::guard_worker
        if {$root ne ""} {
            set url "file://[file normalize $root]"
            set ::macports::sources [list [list $url]]
            set ::macports::sources_default [list $url]
            set ::macports::porturl_prefix_map [dict create $url $url]
        }
        return [dict merge [dict create platform [list $::macports::os_platform $::macports::os_major $::macports::build_arch] base_version [base_version] tcl_version [info patchlevel]] [tool_readings]]
    }

    # bootstrap_reads are what mportinit read, when a survey records
    # (recording_paths): each file, open, glob, exec, and source call it
    # made, with the path, or the command line, and what it answered, and
    # each environment variable it read, as keys. bootstrap_settings are
    # the settings it ended with, each with the configuration file that
    # set it, or default. bootstrap_record returns them, with the aliases
    # Base gives a worker (guard_worker), once a session has evaluated.
    variable bootstrap_reads [dict create]
    variable bootstrap_settings {}
    variable bootstrap_commands {file open glob exec source}
    proc bootstrap_note {command arguments result} {
        variable bootstrap_reads
        switch -- $command {
            file { set entry [list "file [lindex $arguments 0]" [lindex $arguments 1] [string range $result 0 199]] }
            exec - glob { set entry [list $command [string range $arguments 0 199] [string range $result 0 199]] }
            source { set entry [list source [lindex $arguments end] ""] }
            env { set entry [list env [lindex $arguments 0] $result] }
            default { set entry [list $command [lindex $arguments 0] ""] }
        }
        dict set bootstrap_reads $entry 1
    }
    proc bootstrap_env {name1 name2 op} {
        set value <unset>
        if {$name2 eq ""} {
            set name2 *
            set value ""
        } elseif {[info exists ::env($name2)]} {
            set value $::env($name2)
        }
        bootstrap_note env [list $name2] $value
    }
    # bootstrap_wrap puts a recorder in front of the parent's commands that
    # read, and an environment trace, while mportinit runs;
    # bootstrap_unwrap takes them away.
    proc bootstrap_wrap {} {
        variable bootstrap_commands
        foreach command $bootstrap_commands {
            rename ::$command ::dockhand_bootstrap_$command
            proc ::$command args [string map [list @command@ $command] {
                set code [catch {uplevel 1 [list ::dockhand_bootstrap_@command@ {*}$args]} result options]
                ::dockhand::bootstrap_note @command@ $args $result
                dict incr options -level
                return -options $options $result
            }]
        }
        trace add variable ::env read ::dockhand::bootstrap_env
    }
    proc bootstrap_unwrap {} {
        variable bootstrap_commands
        trace remove variable ::env read ::dockhand::bootstrap_env
        foreach command $bootstrap_commands {
            rename ::$command {}
            rename ::dockhand_bootstrap_$command ::$command
        }
    }
    # bootstrap_settle reads the settings mportinit ended with, and which
    # of the configuration files it opened set each, as it reads them.
    proc bootstrap_settle {} {
        variable bootstrap_reads
        variable bootstrap_settings {}
        set origins [dict create]
        foreach entry [dict keys $bootstrap_reads] {
            lassign $entry command path
            if {$command ne "open" || [file tail $path] ni {macports.conf user.conf} || [catch {open $path} channel]} { continue }
            foreach line [split [read $channel] \n] {
                if {[regexp {^(\w+)([ \t]+(.*))?$} $line -> option]} { dict set origins $option $path }
            }
            close $channel
        }
        set options {}
        if {[info exists ::macports::bootstrap_options]} { lappend options {*}[dict keys $::macports::bootstrap_options] }
        if {[info exists ::macports::user_options]} { lappend options {*}$::macports::user_options }
        foreach option [lsort -unique $options] {
            if {[catch {set ::macports::$option} value]} { continue }
            set origin default
            if {[dict exists $origins $option]} { set origin [dict get $origins $option] }
            lappend bootstrap_settings [list $option $value $origin]
        }
    }
    proc bootstrap_record {} {
        variable bootstrap_reads
        variable bootstrap_settings
        variable worker_aliases
        return [list [dict keys $bootstrap_reads] $bootstrap_settings $worker_aliases]
    }

    # model_platform makes this interpreter describe another platform for
    # the rest of the session, a host that is not a Mac describing a macOS,
    # with the pairs macports.ModelVariables builds; every observation
    # after it is modeled, native or not. toolchain is what its developer
    # tools' files are (macports.ToolchainAnswers), which the dispatcher
    # answers from in every worker (toolchain.tcl).
    proc model_platform {overrides toolchain} {
        if {[llength $overrides] == 0 || [llength $overrides] % 2 != 0 || [dict size $toolchain] == 0} {
            error "unsupported modeled platform"
        }
        ::macports::override_vars $overrides
        variable session_modeled 1
        set ::dockhand::toolchain $toolchain
        return [list $::macports::os_platform $::macports::os_major $::macports::build_arch]
    }

    # code_fingerprint is a checksum of each Portfile hook and variant
    # body in a port's worker, the userproc- and variant- procedures Base
    # makes of them (portutil.tcl's target_provides and variant), one of
    # every other procedure, the Portfile's and its PortGroups' own, one
    # of every option's value, and one of each patch it applies, as name
    # and checksum pairs, except the unstable source_date_epoch's raw value.
    # Each is read with the evaluation's root written <source>, so two roots
    # read alike.
    proc code_fingerprint {worker} {
        variable source_root
        variable base_root
        set code [dict create]
        set rest {}
        foreach name [lsort [$worker eval {info procs}]] {
            set text "[$worker eval [list info args $name]]\n[$worker eval [list info body $name]]"
            set text [string map [list $source_root <source> $base_root <source>] $text]
            if {[string match userproc-* $name] || [string match variant-* $name]} {
                dict set code $name [checksum $text]
            } else {
                append rest $name \n $text \n
            }
        }
        dict set code procedures [checksum $rest]
        # Every option's value, each read as the Portfile would, with the
        # port's build directory, which is named for where it was
        # evaluated, written <build>: the options dockhand reads are
        # compared by name, so this says any other moved. A value known
        # to move without an edit is its own, unstable: source_date_epoch
        # is the Portfile's modification time, which is when the
        # evaluation's files were written.
        set placeless [placeholders $worker 1]
        set values {}
        foreach name [lsort [$worker eval {interp aliases {}}]] {
            if {[lindex [$worker eval [list interp alias {} $name]] 0] ne "handle_option"} { continue }
            if {$name in $::dockhand::read_options || $name in {name version revision epoch}} { continue }
            if {[catch {$worker eval [list set ::$name]} value]} { set value "<unset>" }
            set value [string map $placeless $value]
            if {$name eq "source_date_epoch"} {
                # Keep the actual epoch so fidelity can normalize the
                # build arguments that expand it across workspace mtimes.
                dict set code unstable:$name $value
                continue
            }
            append values $name \n $value \n
        }
        dict set code options [checksum $values]
        # The patches the port applies, as they are in its files.
        foreach patch [$worker eval {expr {[exists patchfiles] ? [option patchfiles] : {}}}] {
            set file [file join [$worker eval {option filespath}] $patch]
            if {[file isfile $file]} {
                set channel [open $file rb]
                try { dict set code patch:$patch [checksum [read $channel] 0] } finally { close $channel }
            }
        }
        return $code
    }

    # assumed checks a port's worker for what the assumption manifest says
    # its PortGroups define, by the version each was loaded at: each
    # option or procedure it lacks, and why, as name and problem pairs,
    # and for a procedure, each fact it feeds with the same problem, so
    # the rules reading the fact are inconclusive rather than reading its
    # absence as an answer.
    proc assumed {worker} {
        set missing {}
        if {[catch {$worker eval {if {[info exists PortInfo(portgroups)]} { set PortInfo(portgroups) }}} groups]} { return $missing }
        foreach group $groups {
            lassign $group name version
            foreach entry $::dockhand::portgroup_assumptions {
                lassign $entry assumed_name assumed_version options procs feeds
                if {$assumed_name ne $name || $assumed_version ne $version} { continue }
                foreach command [concat $options $procs] {
                    if {![llength [$worker eval [list info commands ::$command]]]} {
                        set kind [expr {$command in $options ? "option" : "procedure"}]
                        set problem "the $name $version PortGroup no longer defines the $kind $command, which dockhand relies on"
                        lappend missing $command $problem
                        if {[dict exists $feeds $command]} {
                            foreach fact [dict get $feeds $command] { lappend missing $fact $problem }
                        }
                    }
                }
            }
        }
        return $missing
    }

    # placeholders is the string map that writes where a port was
    # evaluated as words: its build directory, named for that place, as
    # <build>, and with sources, the trees' roots as <source>, so two
    # evaluations of one port in two places read alike. The one map, where
    # the code checksum and the read options each wrote theirs (the
    # architecture review of 5897a82, R3-26).
    proc placeholders {worker {sources 0}} {
        variable source_root
        variable base_root
        set map [list [file dirname [$worker eval {option workpath}]] <build>]
        if {$sources} { lappend map $source_root <source> $base_root <source> }
        return $map
    }

    # checksum tells two texts apart: their CRC-32 and Adler-32, which Tcl
    # has without a package.
    proc checksum {text {encode 1}} {
        set bytes [expr {$encode ? [encoding convertto utf-8 $text] : $text}]
        format %08x%08x [zlib crc32 $bytes] [zlib adler32 $bytes]
    }

    # metadata reports a port that attempted a refused effect by its
    # refusals alone, dockhand.refused, whether or not it opened.
    # metadata evaluates a port, with the master's exec closed where the
    # context is modelled (closed_for).
    proc metadata {portdir subport args} {
        return [closed_for [list ::dockhand::evaluate_metadata $portdir $subport {*}$args]]
    }
    proc evaluate_metadata {portdir subport args} {
        variable refusals {}
        set opts {}
        if {$subport ne ""} { lappend opts subport $subport }
        if {[catch {mportopen "file://$portdir" $opts $args} handle options]} {
            if {[llength $refusals]} { return [dict create dockhand.refused $refusals] }
            # An evaluation a closed answer ended is a context the model
            # has no answer for, named by the call (#110).
            variable closed_calls
            foreach closed [lreverse $closed_calls] {
                lassign $closed call words
                if {[string first $words $handle] >= 0} { return [dict create dockhand.unanswered $call] }
            }
            return -options $options $handle
        }
        try {
            if {[catch {dict create {*}[mportinfo $handle]} out]} { incompatible "metadata dictionary could not be read" }
            set worker [ditem_key $handle workername]
            check_worker $worker
            set failures [dict create]
            # The options read are the one list Go holds, macports.ReadOptions,
            # set before this script is sourced. The port's build directory,
            # named for where it was evaluated, is written <build>, as the
            # code checksum writes it: a PEP 517 port's build.pre_args is its
            # build target, "--wheel --outdir <workpath>", and two evaluations
            # of one port read as build.pre_args changed (pyinfra, field
            # testing at 30eaf4cc). The directory options keep their paths,
            # which are read against worksrcpath below: cargo.dir, patch.dir,
            # and the build systems' build.dir, cmake.source_dir, and
            # configure.dir (macports.BuildDirectories).
            set placeless [::dockhand::placeholders $worker]
            foreach field $::dockhand::read_options {
                if {[$worker eval [list exists $field]]} {
                    if {[catch {$worker eval [list option $field]} value]} {
                        dict set failures $field $value
                    } elseif {$field in {cargo.dir patch.dir build.dir cmake.source_dir configure.dir}} {
                        dict set out $field $value
                    } else {
                        dict set out $field [string map $placeless $value]
                    }
                }
            }
            # What dockhand relies on the port's PortGroups to define, the one
            # manifest Go holds (macports.PortGroupAssumptions): an option or
            # procedure a PortGroup no longer defines is an option error, and
            # a procedure's on the facts it feeds as well, so the rules that
            # read either are inconclusive rather than wrong.
            foreach {name problem} [::dockhand::assumed $worker] {
                if {![dict exists $failures $name]} { dict set failures $name $problem }
            }
            # The effective livecheck, resolved the way port livecheck does and
            # with the tree's own checker definitions under
            # _resources/port1.0/livecheck, so a type such as pypi becomes the
            # regex it stands for and dockhand never restates what MacPorts
            # already knows. The declared type is kept beside it.
            if {![catch {$worker eval {
                apply {{} {
                    # Base's own globals for this (portlivecheck_run.tcl):
                    # master-sites.tcl reads livecheck.distname, and every
                    # port on a plain master site's default livecheck read
                    # as unresolved without it (batch 30).
                    global livecheck.url livecheck.type livecheck.md5 livecheck.regex \
                           livecheck.branch livecheck.name livecheck.distname livecheck.version \
                           livecheck.ignore_sslcert livecheck.compression livecheck.curloptions \
                           livecheck.user_agent homepage master_sites name subport
                    set declared ${livecheck.type}
                    set has_master_sites [info exists master_sites]
                    set has_homepage [info exists homepage]
                    if {!$has_homepage} { set livecheck.url {} }
                    set types_dir [getdefaultportresourcepath "port1.0/livecheck"]
                    # Tcl 9's glob returns nothing where 8.6 raised an
                    # error; a tree without checker definitions has no
                    # effective livecheck on either.
                    set available_types [glob -nocomplain -directory $types_dir -tails -types f *.tcl]
                    if {![llength $available_types]} { error "no livecheck types under $types_dir" }
                    set available_types [regsub -all {\.tcl} [join $available_types |] {}]
                    if {${livecheck.type} eq "default"} {
                        if {$has_master_sites} {
                            foreach {master_site} ${master_sites} {
                                if {[regexp "^($available_types)(?::(\[^:\]+))?" ${master_site} _ site subdir]} {
                                    set subdirs [split $subdir /]
                                    if {[llength $subdirs] > 1} {
                                        if {[lindex $subdirs 0] eq "project"} {
                                            set subdir [lindex $subdirs 1]
                                        } else {
                                            set subdir ""
                                        }
                                    }
                                    if {${subdir} ne "" && ${livecheck.name} eq "default"} {
                                        set livecheck.name ${subdir}
                                    }
                                    set livecheck.type ${site}
                                    break
                                }
                            }
                        }
                        if {${livecheck.type} eq "default"} {
                            set livecheck.type "fallback"
                        }
                        if {$has_homepage} {
                            if {[regexp {^http://code.google.com/p/([^/]+)} $homepage _ tag]} {
                                set livecheck.type "googlecode"
                            } elseif {[regexp {^http://www.gnu.org/software/([^/]+)} $homepage _ tag]} {
                                set livecheck.type "gnu"
                            }
                        }
                    }
                    if {${livecheck.type} in [split $available_types "|"]} {
                        source "$types_dir/${livecheck.type}.tcl"
                    }
                    set livecheck.url [join ${livecheck.url}]
                    list $declared ${livecheck.type} ${livecheck.url} ${livecheck.regex} ${livecheck.name}
                }}
            }} effective]} {
                dict set out dockhand.livecheck_declared [lindex $effective 0]
                dict set out livecheck.type [lindex $effective 1]
                dict set out livecheck.url [lindex $effective 2]
                dict set out livecheck.regex [lindex $effective 3]
                dict set out livecheck.name [lindex $effective 4]
                foreach field {livecheck.type livecheck.url livecheck.regex} { dict unset failures $field }
            }
            if {![catch {$worker eval {
                apply {{} {
                    if {[exists replaced_by] && [option replaced_by] ne ""} { return 1 }
                    if {[llength [option distfiles]] || [option use_configure]} { return 0 }
                    set target ${::org.macports.build}
                    if {[llength [ditem_key $target pre]] || [llength [ditem_key $target post]]} { return 0 }
                    set procedure user[ditem_key $target procedure]
                    if {![llength [info procs $procedure]]} { return 0 }
                    expr {[string trim [info body $procedure]] eq {global {*}[info globals]}}
                }}
            }} value]} {
                dict set out dockhand.metadata_only $value
            } else {
                dict set failures dockhand.metadata_only "cannot tell whether the port builds anything: $value"
            }
            foreach field {cargo.dir patch.dir build.dir cmake.source_dir configure.dir} {
                if {![dict exists $out $field]} { continue }
                set source [$worker eval {file normalize [option worksrcpath]}]
                set directory [file normalize [dict get $out $field]]
                if {$directory eq $source} {
                    dict set out $field @worksrc@
                } elseif {[string first "${source}/" $directory] == 0} {
                    dict set out $field "@worksrc@/[string range $directory [expr {[string length $source] + 1}] end]"
                } else {
                    # Outside it, as CMake's build.dir, ${workpath}/build, is,
                    # the build directory is written <build>, so two
                    # evaluations of one port read alike.
                    dict set out $field [string map $placeless [dict get $out $field]]
                }
            }
            if {[catch {fetch_details $worker} fetch]} {
                dict set failures fetch.archive_compatible "MacPorts Base [base_version]: $fetch; automatic archive preparation is unavailable; update Base or prepare this port manually"
            } else {
                dict set out fetch_details $fetch
            }
            # Whether Base's livecheck runs as declared: its own procedure,
            # no post hooks, and no pre hook but a known one. The php 1.1
            # PortGroup's pre-livecheck turns livecheck off for a subport
            # that keeps the first version its Portfile set, and leaves the
            # port, and a subport whose version was changed, alone; a
            # subport it turns off is reported with the livecheck type
            # Base would run, none, so discovery reads the port's own, as
            # it does a python stub's. Its body is matched whole,
            # whitespace aside, so an edited hook is an unknown one. Under
            # apply, so the probe's variables are its own.
            if {[catch {$worker eval {
                apply {{} {
                    set target ${::org.macports.livecheck}
                    if {[ditem_key $target procedure] ne "portlivecheck::livecheck_main" || [llength [ditem_key $target post]]} { return {0 0} }
                    set php {global {*}[info globals] global name subport version php._first_version if {${name} ne ${subport} && ${name} ne "php" && ${version} eq ${php._first_version}} { livecheck.type none }}
                    set off 0
                    foreach hook [ditem_key $target pre] {
                        if {![llength [info procs user${hook}]] || ![info exists ::php._first_version]} { return {0 0} }
                        if {[string trim [regsub -all {\s+} [info body user${hook}] " "]] ne $php} { return {0 0} }
                        if {$::name ne $::subport && $::name ne "php" && $::version eq ${::php._first_version}} { set off 1 }
                    }
                    list 1 $off
                }}
            }} standard]} {
                dict set failures dockhand.livecheck_standard "cannot inspect livecheck target"
            } else {
                lassign $standard standard off
                dict set out dockhand.livecheck_standard $standard
                if {$off} {
                    dict set out livecheck.type none
                    dict unset failures livecheck.type
                }
            }
            dict set out dockhand.base_version [base_version]
            # Whether the port is known to fail here, as MacPorts tests it,
            # string is true -strict, and whether its platforms exclude this
            # release, as Base's own _handle_platforms decides it, which
            # defaults known_fail to yes where they do: a port that declares
            # no known_fail can still be one, and the reason is its
            # platforms. Base's default is caught while the check runs, and
            # put back; a Base without the procedure leaves it unsaid.
            if {[catch {$worker eval {expr {[exists known_fail] && [string is true -strict [option known_fail]] ? 1 : 0}}} known]} {
                dict set failures dockhand.known_fail $known
            } else {
                dict set out dockhand.known_fail $known
            }
            if {[catch {$worker eval {
                apply {{} {
                    if {![llength [info procs ::_handle_platforms]] || ![llength [info procs ::default]]} { return "" }
                    set ::dockhand_platforms_compatible 1
                    rename ::default ::dockhand_default
                    proc ::default {option value} { if {$option eq "known_fail"} { set ::dockhand_platforms_compatible 0 } }
                    set failed [catch {::_handle_platforms platforms set [option platforms]} problem]
                    rename ::default {}
                    rename ::dockhand_default ::default
                    if {$failed} { error $problem }
                    return $::dockhand_platforms_compatible
                }}
            }} compatible]} {
                dict set failures dockhand.platforms_compatible $compatible
            } elseif {$compatible ne ""} {
                dict set out dockhand.platforms_compatible $compatible
            }
            # The Xcode the port requires on this macOS where the modelled
            # one is older, or none: minimum_xcodeversions, the xcodeversion
            # PortGroup's documented option, which it refuses by before
            # extracting. sand-runner's {24 26.0} read as a failed build on
            # macOS 15 with Xcode 16.4 (the sand-runner port); empty where
            # it's met or declared for another macOS.
            if {[catch {$worker eval {
                apply {{} {
                    if {![exists minimum_xcodeversions]} { return "" }
                    foreach {major minimum} [concat {*}[option minimum_xcodeversions]] {
                        if {$major != [option os.major]} { continue }
                        if {![info exists ::xcodeversion] || $::xcodeversion eq "none" || [vercmp $::xcodeversion $minimum] < 0} {
                            return $minimum
                        }
                    }
                    return ""
                }}
            }} minimum]} {
                dict set failures dockhand.minimum_xcode $minimum
            } elseif {$minimum ne ""} {
                dict set out dockhand.minimum_xcode $minimum
                # And the Xcode the environment is modelled with, which
                # the minimum isn't met by, for the person to read.
                dict set out dockhand.xcode [$worker eval {
                    expr {[info exists ::xcodeversion] ? $::xcodeversion : "none"}
                }]
            }
            # The PortGroups the port loads, as Base records them for the
            # registry and the PortIndex: each name, version, and the file
            # it was sourced from, written <source> where the tree's, so a
            # difference between two evaluations can be put down to
            # _resources.
            if {[catch {$worker eval {
                if {[info exists PortInfo(portgroups)]} { set PortInfo(portgroups) }
            }} groups]} {
                dict set failures dockhand.portgroups $groups
            } else {
                set sources [::dockhand::placeholders $worker 1]
                dict set out dockhand.portgroups [lmap group $groups {
                    list [lindex $group 0] [lindex $group 1] [string map $sources [lindex $group 2]]
                }]
            }
            # The Python the python PortGroup would build the port with, were
            # python.default_version not pinned: its own default of it,
            # python_get_default_version, which Portfiles call too, as it
            # says in the port, capped at the newest of its python.versions;
            # and as it says for a port that names none, its proc run as it
            # is in an empty interpreter, since a port not named py- that
            # pins the version has python.versions set to the pin
            # (python_set_default_version). Which applies is the Go side's
            # (macports.PortInfo.PythonPinned). A port without the PortGroup
            # has neither.
            if {[$worker eval {llength [info procs python_get_default_version]}]} {
                if {[catch {$worker eval python_get_default_version} python]} {
                    dict set failures dockhand.python_default $python
                } else {
                    dict set out dockhand.python_default $python
                }
                if {[catch {
                    set probe [interp create -safe]
                    try {
                        $probe eval [list proc default {} [$worker eval {info body python_get_default_version}]]
                        $probe eval default
                    } finally {
                        interp delete $probe
                    }
                } python]} {
                    dict set failures dockhand.python_group_default $python
                } else {
                    dict set out dockhand.python_group_default $python
                }
            }
            # Whether the port declares tests, read as MacPorts reads it,
            # tbool test.run: an option Base gives no default, so unset is
            # off, not unknown.
            if {[catch {$worker eval {tbool test.run}} tests]} {
                dict set failures dockhand.test_run $tests
            } else {
                dict set out dockhand.test_run $tests
            }
            foreach field {fetch.user fetch.password fetch_credentials macports::fetch_credentials} {
                dict unset out $field
            }
            if {[catch {fetch_credentials $worker} credentials]} {
                set credentials 1
                dict set failures fetch.has_credentials "cannot determine applicable fetch credentials"
            }
            dict set out fetch.has_credentials $credentials
            # The port's code that no option shows: its phases' bodies, its
            # variants' and its own procedures, which a change record
            # compares (fidelity.Changes).
            # The fetch plan and what the verdict weighs are taken before
            # the code fingerprint's walk, which reads every option the
            # port has to checksum its value: every option Go reads by name
            # and the whole fetch plan are final by then, and what the walk
            # reads reaches only the checksum, which compares two
            # evaluations of one context. Its closed reads stay in the
            # ledger, marked as the fingerprint's, and aren't weighed (#110).
            if {$::dockhand::observing} {
                set observed [observation_details $worker]
                $worker eval {set ::dockhand_dispatcher::walking 1}
            }
            if {[catch {code_fingerprint $worker} code]} {
                dict set failures dockhand.code "cannot read the port's procedures: $code"
            } else {
                dict set out dockhand.code $code
            }
            dict set out option_errors $failures
            if {$::dockhand::observing} { dict set out dockhand.observation $observed }
            if {[llength $refusals]} { return [dict create dockhand.refused $refusals] }
            return $out
        } finally {
            mportclose $handle
        }
    }

    # lint runs Base's lint target on a port as the guest's port lint
    # does, with --nitpick where nitpick, through the dispatcher like any
    # evaluation, and returns what it warned of and what it called an
    # error, each line once: the warnings and errors as Base's ui_warn
    # and ui_error say them, read while lint runs. Base's lint looks each
    # dependency, conflict, and replaced_by up in the sources' PortIndex,
    # which an evaluation's tree hasn't; those lookups answer found, so
    # what is said is the Portfile's own lines and options, not the index.
    proc lint {portdir subport nitpick} {
        return [closed_for [list ::dockhand::evaluate_lint $portdir $subport $nitpick]]
    }
    proc evaluate_lint {portdir subport nitpick} {
        variable refusals {}
        variable lint_said [dict create warn {} error {}]
        set opts {}
        if {$subport ne ""} { lappend opts subport $subport }
        if {$nitpick} { lappend opts ports_lint_nitpick yes }
        if {[catch {mportopen "file://$portdir" $opts {}} handle options]} {
            if {[llength $refusals]} { return [dict create dockhand.refused $refusals] }
            return -options $options $handle
        }
        set saved {}
        foreach priority {warn error} {
            if {[llength [info commands ::ui_$priority]]} {
                rename ::ui_$priority ::dockhand_lint_ui_$priority
                lappend saved $priority
            }
            proc ::ui_$priority {args} [string map [list @priority@ $priority] {
                set message [lindex $args end]
                if {$message ni [dict get $::dockhand::lint_said @priority@]} {
                    dict lappend ::dockhand::lint_said @priority@ $message
                }
            }]
        }
        rename ::mportlookup ::dockhand_lint_mportlookup
        proc ::mportlookup {name} { list $name [list name $name] }
        try {
            mportexec $handle lint
        } finally {
            rename ::mportlookup {}
            rename ::dockhand_lint_mportlookup ::mportlookup
            foreach priority {warn error} {
                rename ::ui_$priority {}
                if {$priority in $saved} { rename ::dockhand_lint_ui_$priority ::ui_$priority }
            }
            mportclose $handle
        }
        if {[llength $refusals]} { return [dict create dockhand.refused $refusals] }
        return [list [dict get $lint_said warn] [dict get $lint_said error]]
    }
}
::tclrpc::register probe ::dockhand::probe
::tclrpc::register tool_readings ::dockhand::tool_readings
::tclrpc::register initialize ::dockhand::initialize
::tclrpc::register model_platform ::dockhand::model_platform
::tclrpc::register metadata ::dockhand::metadata
::tclrpc::register bootstrap_record ::dockhand::bootstrap_record
::tclrpc::register lint ::dockhand::lint

// MIT License
//
// Copyright (c) 2022-2026 GoAkt Team
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

package actor

import (
	"strings"
)

type nameType int

const (
	rebalancerType nameType = iota
	relocationWorkerType
	rootGuardianType
	userGuardianType
	systemGuardianType
	deathWatchType
	deadletterType
	singletonManagerType
	topicActorType
	noSenderType
	peersStatesWriterType
	replicatorType
)

const (
	// eventsTopic defines the events topic
	eventsTopic = "topic.events"

	reservedNamesPrefix                  = "GoAkt"
	routeeNamePrefix                     = "Routee"
	reliableProducerControllerNamePrefix = "GoAktReliableProducerController-"
	reliableConsumerControllerNamePrefix = "GoAktReliableConsumerController-"
)

var (
	reservedNames = map[nameType]string{
		rebalancerType:        "GoAktRebalancer",
		relocationWorkerType:  "GoAktRelocationWorker",
		rootGuardianType:      "GoAktRootGuardian",
		userGuardianType:      "GoAktUserGuardian",
		systemGuardianType:    "GoAktSystemGuardian",
		deathWatchType:        "GoAktDeathWatch",
		deadletterType:        "GoAktDeadletter",
		singletonManagerType:  "GoAktSingletonManager",
		topicActorType:        "GoAktTopicActor",
		noSenderType:          "GoAktNoSender",
		peersStatesWriterType: "GoAktPeerStatesWriter",
		replicatorType:        "GoAktReplicator",
	}
)

func isSystemName(name string) bool {
	return strings.HasPrefix(name, reservedNamesPrefix)
}

// isRelocationWorkerName reports whether name belongs to a relocation worker,
// the system actor the relocator spawns for each departed node.
func isRelocationWorkerName(name string) bool {
	return strings.HasPrefix(name, reservedNames[relocationWorkerType])
}

// isReliableDeliveryControllerName reports whether name belongs to one of the
// reserved reliable-delivery controller namespaces.
func isReliableDeliveryControllerName(name string) bool {
	return strings.HasPrefix(name, reliableProducerControllerNamePrefix) ||
		strings.HasPrefix(name, reliableConsumerControllerNamePrefix)
}

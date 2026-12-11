// rtcheck: offline check of the RT-K3S "RealTime" scheduler plugin
// (vendor/k8s.io/kubernetes/pkg/scheduler/framework/plugins/realtime).
// It builds synthetic nodes/pods, calls Filter, Score and Less directly and
// checks the behaviour described in the plugin source (utilisation admission
// test against 0.95*CPU capacity, criticality-C isolation, packing/spreading
// scores, criticality-ordered queue). Copied to cmd/rtcheck inside the image.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/realtime"
)

type lister struct{ m map[string]*framework.NodeInfo }

func (l lister) NodeInfos() framework.NodeInfoLister { return l }
func (l lister) List() ([]*framework.NodeInfo, error) {
	r := []*framework.NodeInfo{}
	for _, n := range l.m {
		r = append(r, n)
	}
	return r, nil
}
func (l lister) HavePodsWithAffinityList() ([]*framework.NodeInfo, error)             { return nil, nil }
func (l lister) HavePodsWithRequiredAntiAffinityList() ([]*framework.NodeInfo, error) { return nil, nil }
func (l lister) Get(n string) (*framework.NodeInfo, error) {
	if ni, ok := l.m[n]; ok {
		return ni, nil
	}
	return nil, fmt.Errorf("node %s not found", n)
}

// handle implements only SnapshotSharedLister (the only method the plugin uses).
type handle struct {
	framework.Handle
	l lister
}

func (h handle) SnapshotSharedLister() framework.SharedLister { return h.l }

func node(name string, cpu int64, crit string) *v1.Node {
	n := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}}}
	if crit != "" {
		n.Labels["RealTimeCriticality"] = crit
	}
	q := *resource.NewQuantity(cpu, resource.DecimalSI)
	n.Status.Capacity = v1.ResourceList{v1.ResourceCPU: q}
	n.Status.Allocatable = v1.ResourceList{v1.ResourceCPU: q}
	return n
}

func pod(name, crit string, wcet, deadline int32) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name)},
		Spec: v1.PodSpec{Containers: []v1.Container{{
			Name: "c", Image: "busybox",
			RealTime: v1.RealTime{Criticality: crit, RTWcet: wcet, RTDeadline: deadline, RTPeriod: deadline},
		}}},
	}
}

var fails int

func check(ok bool, format string, a ...interface{}) {
	tag := "PASS"
	if !ok {
		tag = "FAIL"
		fails++
	}
	fmt.Printf("[rtcheck] %s: %s\n", tag, fmt.Sprintf(format, a...))
}

func main() {
	// Existing RT load: nodeA1 already runs U=2.0 (2 tasks 50/50), nodeA2 runs U=0.5.
	nA1 := framework.NewNodeInfo(pod("load1", "A", 50, 50), pod("load2", "A", 50, 50))
	nA1.SetNode(node("nodeA1", 4, "A"))
	nA2 := framework.NewNodeInfo(pod("load3", "A", 50, 100))
	nA2.SetNode(node("nodeA2", 4, "A"))
	nC := framework.NewNodeInfo()
	nC.SetNode(node("nodeC", 4, "C"))
	nPlain := framework.NewNodeInfo()
	nPlain.SetNode(node("plain", 4, ""))
	h := handle{l: lister{m: map[string]*framework.NodeInfo{
		"nodeA1": nA1, "nodeA2": nA2, "nodeC": nC, "plain": nPlain}}}
	p, err := realtime.New(nil, h)
	if err != nil {
		fmt.Println("[rtcheck] cannot create plugin:", err)
		os.Exit(1)
	}
	pl := p.(*realtime.RealTime)
	ctx := context.Background()
	fmt.Printf("[rtcheck] plugin %q created (Filter, Score, QueueSort)\n", pl.Name())

	// Filter / admission test
	pa := pod("taskA", "A", 30, 100) // U=0.3
	pc := pod("taskC", "C", 30, 100)
	big := pod("big", "A", 190, 100) // U=1.9
	fmt.Printf("[rtcheck] node thresholds: nodeA1=%.2f nodeA2=%.2f (0.95*CPU)\n",
		realtime.GetNodeThreshold(nA1), realtime.GetNodeThreshold(nA2))
	st := pl.Filter(ctx, nil, pa, nA1)
	check(st.IsSuccess(), "crit-A pod U=0.3 fits nodeA1 (U 2.0->%.2f <= 3.80)", realtime.GetNodeNewUT(pa, nA1))
	st = pl.Filter(ctx, nil, big, nA1)
	check(!st.IsSuccess(), "crit-A pod U=1.9 rejected on nodeA1 (U 2.0->%.2f > 3.80): %v", realtime.GetNodeNewUT(big, nA1), st.Reasons())
	st = pl.Filter(ctx, nil, big, nA2)
	check(st.IsSuccess(), "crit-A pod U=1.9 fits nodeA2 (U 0.5->%.2f)", realtime.GetNodeNewUT(big, nA2))
	check(!pl.Filter(ctx, nil, pa, nC).IsSuccess(), "crit-A pod rejected on criticality-C (isolated) node")
	check(pl.Filter(ctx, nil, pc, nC).IsSuccess(), "crit-C pod accepted on criticality-C node")
	check(!pl.Filter(ctx, nil, pc, nA2).IsSuccess(), "crit-C pod rejected on non-C node")
	check(!pl.Filter(ctx, nil, pa, nPlain).IsSuccess(), "RT pod rejected on node without RealTimeCriticality label")

	// Score
	sA1, _ := pl.Score(ctx, nil, pa, "nodeA1")
	sA2, _ := pl.Score(ctx, nil, pa, "nodeA2")
	fmt.Printf("[rtcheck] score crit-A: nodeA1=%d nodeA2=%d\n", sA1, sA2)
	check(sA1 > sA2, "crit-A scoring packs onto the more loaded node (%d > %d)", sA1, sA2)
	sC1, _ := pl.Score(ctx, nil, pod("x", "C", 30, 100), "nodeA1")
	sC2, _ := pl.Score(ctx, nil, pod("x", "C", 30, 100), "nodeA2")
	fmt.Printf("[rtcheck] score crit-C: nodeA1=%d nodeA2=%d\n", sC1, sC2)
	check(sC2 > sC1, "crit-C scoring spreads onto the less loaded node (%d > %d)", sC2, sC1)
	sB1, _ := pl.Score(ctx, nil, pod("x", "B", 30, 100), "nodeA1")
	sB2, _ := pl.Score(ctx, nil, pod("x", "B", 30, 100), "nodeA2")
	fmt.Printf("[rtcheck] score crit-B: nodeA1=%d nodeA2=%d\n", sB1, sB2)
	check(sB1 >= 0 && sB1 <= 100 && sB2 >= 0 && sB2 <= 100, "crit-B scores in [0,100]")

	// QueueSort
	t0 := time.Now()
	q := func(pd *v1.Pod, dt int) *framework.QueuedPodInfo {
		return &framework.QueuedPodInfo{PodInfo: framework.NewPodInfo(pd), Timestamp: t0.Add(time.Duration(dt) * time.Second)}
	}
	qa, qb, qc := q(pod("a", "A", 1, 10), 0), q(pod("b", "B", 1, 10), 1), q(pod("c", "C", 1, 10), 2)
	qn := q(pod("n", "", 0, 0), -1)
	check(pl.Less(qc, qb) && pl.Less(qb, qa), "queue order by criticality: C before B before A")
	check(pl.Less(qa, qn) && !pl.Less(qn, qa), "RT pod queued before non-RT pod (even if older)")
	qa2 := q(pod("a2", "A", 1, 10), 5)
	check(pl.Less(qa, qa2) && !pl.Less(qa2, qa), "same criticality: FIFO by timestamp")

	if fails == 0 {
		fmt.Println("[rtcheck] RESULT: PASS")
	} else {
		fmt.Printf("[rtcheck] RESULT: FAIL (%d checks failed)\n", fails)
		os.Exit(1)
	}
}
